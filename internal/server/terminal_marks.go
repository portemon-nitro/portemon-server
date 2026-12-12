package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

// --- owner deletion, views, and saves ---

func (s *Server) deleteTerminalPublication(w http.ResponseWriter, r *http.Request, kind, column, value string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if kind == terminalKindVideo {
		if !validTerminalVideoNumber(value) {
			s.writeError(w, r, invalidRequest("video_number must be twelve decimal digits"))
			return
		}
	} else if !canonicalUUID(value) {
		s.writeError(w, r, invalidRequest("publication_id must be a canonical UUID"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	// Visibility withdrawal is a terminal transition owned by the
	// publication tombstone itself (resource identity): the body
	// is constant and re-deletion is inert, so no receipt row is
	// required and owner deletion stays possible at exhausted
	// logical and physical-reserve capacity. The retained
	// tombstone keeps the row (and its existing charge) until
	// cleanup purges it.
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodDelete, r.URL.Path, key, []byte("{}"), receiptResourceIdentity, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		row := tx.QueryRowContext(ctx,
			"SELECT "+terminalPublicationColumns+" FROM terminal_publications WHERE "+column+" = ? AND kind = ?",
			value, kind)
		pub, err := scanTerminalPublication(row)
		if errors.Is(err, sql.ErrNoRows) {
			return mutationReply{}, notFoundError()
		}
		if err != nil {
			return mutationReply{}, err
		}
		if pub.ownerID != p.accountID {
			return mutationReply{}, notFoundError()
		}
		if !pub.deletedAt.Valid {
			if _, execErr := tx.ExecContext(ctx,
				"UPDATE terminal_publications SET deleted_at = ? WHERE id = ?",
				s.now().Unix(), pub.id); execErr != nil {
				return mutationReply{}, execErr
			}
			pub.deletedAt = sql.NullInt64{Int64: s.now().Unix(), Valid: true}
		}
		body, encErr := encodeReply(map[string]any{
			"publication_id": pub.id,
			"deleted":        true,
		})
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusOK, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// terminalPublicationVisibleTx reports whether the publication
// is currently publicly visible: not deleted, not expired, and
// owned by an account that is not banned. Missing, deleted,
// expired, and banned-owned rows are indistinguishable to the
// caller and all read as not found.
func (s *Server) terminalPublicationVisibleTx(ctx context.Context, tx *sql.Tx, pub terminalPublicationRow) (bool, error) {
	var visible int
	err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM terminal_publications p
		 JOIN account_moderation m ON m.account_id = p.owner_account_id
		 WHERE p.id = ? AND p.deleted_at IS NULL AND p.expires_at > ? AND m.banned_at IS NULL`,
		pub.id, s.now().Unix()).Scan(&visible)
	if err != nil {
		return false, err
	}
	return visible > 0, nil
}

func (s *Server) recordTerminalMark(w http.ResponseWriter, r *http.Request, kind, column, value, viewKind string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if kind == terminalKindVideo {
		if !validTerminalVideoNumber(value) {
			s.writeError(w, r, invalidRequest("video_number must be twelve decimal digits"))
			return
		}
	} else if !canonicalUUID(value) {
		s.writeError(w, r, invalidRequest("publication_id must be a canonical UUID"))
		return
	}
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		rawBody = []byte("{}")
	}
	var empty emptyRequest
	if err := decodeJSONBytes(rawBody, &empty); err != nil {
		s.writeError(w, r, err)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptFull, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		row := tx.QueryRowContext(ctx,
			"SELECT "+terminalPublicationColumns+" FROM terminal_publications WHERE "+column+" = ? AND kind = ?",
			value, kind)
		pub, loadErr := scanTerminalPublication(row)
		if errors.Is(loadErr, sql.ErrNoRows) {
			return mutationReply{}, notFoundError()
		}
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		visible, visErr := s.terminalPublicationVisibleTx(ctx, tx, pub)
		if visErr != nil {
			return mutationReply{}, visErr
		}
		if !visible {
			return mutationReply{}, notFoundError()
		}
		mark := func() (mutationReply, error) {
			body, encErr := encodeReply(map[string]any{
				"publication_id": pub.id,
				"views":          strconv.FormatInt(pub.views, 10),
				"saved":          strconv.FormatInt(pub.saves, 10),
			})
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		if viewKind == "view" && pub.ownerID == p.accountID {
			return mark()
		}
		var existing int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM terminal_views WHERE publication_id = ? AND viewer_account_id = ? AND kind = ?",
			pub.id, p.accountID, viewKind).Scan(&existing); err != nil {
			return mutationReply{}, err
		}
		if existing > 0 {
			return mark()
		}
		if viewKind == "view" {
			var itemViews int64
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM terminal_views WHERE publication_id = ? AND kind = 'view'",
				pub.id).Scan(&itemViews); err != nil {
				return mutationReply{}, err
			}
			if itemViews >= terminalMaxViewsPerItem {
				return mutationReply{}, quotaError("view limit reached for this publication")
			}
		}
		var viewerRows int64
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM terminal_views WHERE viewer_account_id = ?", p.accountID).Scan(&viewerRows); err != nil {
			return mutationReply{}, err
		}
		if viewerRows >= terminalMaxViewerRows {
			return mutationReply{}, quotaError("viewer row limit reached")
		}
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
			return mutationReply{}, err
		}
		if _, execErr := tx.ExecContext(ctx,
			"INSERT INTO terminal_views (publication_id, viewer_account_id, kind, created_at) VALUES (?, ?, ?, ?)",
			pub.id, p.accountID, viewKind, s.now().Unix()); execErr != nil {
			return mutationReply{}, execErr
		}
		counter := "views"
		if viewKind == "saved" {
			counter = "saves"
		}
		if _, execErr := tx.ExecContext(ctx,
			"UPDATE terminal_publications SET "+counter+" = "+counter+" + 1 WHERE id = ?", pub.id); execErr != nil {
			return mutationReply{}, execErr
		}
		if viewKind == "view" {
			pub.views++
		} else {
			pub.saves++
		}
		encoded, markErr := mark()
		if markErr != nil {
			return mutationReply{}, markErr
		}
		// writeOnce's receipt pass admits the final view
		// growth plus this receipt in one aggregate scan.
		return encoded, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// runTerminalCleanup purges retained publications past their
// tombstone window and ranking rows past the retained weeks, in
// bounded batches. Visibility is decided at read time, so a
// purge only reclaims storage.
func (s *Server) runTerminalCleanup(ctx context.Context) {
	now := s.now().Unix()
	cutoff := now - int64(receiptRetention/time.Second)
	purgeable := `(deleted_at IS NOT NULL AND deleted_at < ?) OR expires_at < ?`
	// One bounded parent deletion: the foreign keys cascade to
	// terminal_video_species and terminal_views in the same
	// statement, so children can never be deleted ahead of a
	// retained parent.
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM terminal_publications WHERE id IN
			(SELECT id FROM terminal_publications WHERE `+purgeable+` LIMIT 100)`,
		cutoff, cutoff); err != nil {
		s.log.Debug("terminal cleanup batch failed", slog.String("error", err.Error()))
	}
	week, ok := terminalWeekFor(s.now())
	if !ok {
		return
	}
	oldestRetained := week - 3
	if oldestRetained <= 0 {
		return
	}
	if _, err := s.db.ExecContext(ctx,
		"DELETE FROM terminal_rankings WHERE rowid IN (SELECT rowid FROM terminal_rankings WHERE week < ? LIMIT 100)",
		oldestRetained); err != nil {
		s.log.Debug("terminal ranking cleanup batch failed", slog.String("error", err.Error()))
	}
}
