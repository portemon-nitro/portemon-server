package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"net/http"
)

func (s *Server) terminalPublishPreamble(w http.ResponseWriter, r *http.Request, bodyLimit int64, upload bool) (principal, []byte, func(), bool) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return principal{}, nil, nil, false
	}
	if !s.requireEpoch(w, r) {
		return principal{}, nil, nil, false
	}
	if !s.normalAllowed(w, r, p) {
		return principal{}, nil, nil, false
	}
	release := func() {}
	if upload {
		select {
		case s.uploadSem <- struct{}{}:
		default:
			w.Header().Set("Retry-After", "5")
			s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "upload_busy", "too many uploads are in flight", true))
			return principal{}, nil, nil, false
		}
		release = func() { <-s.uploadSem }
	}
	rawBody, err := readRawBody(w, r, bodyLimit)
	if err != nil {
		release()
		s.writeError(w, r, err)
		return principal{}, nil, nil, false
	}
	return p, rawBody, release, true
}

type terminalPublishOpts struct {
	bodyLimit int64
	upload    bool
}

type terminalPublishInsertArgs struct {
	ctx           context.Context
	tx            *sql.Tx
	p             principal
	profile       publicTrainerProfile
	canonical     []byte
	requestHash   []byte
	publicationID string
	projections   terminalProjections
}

// terminalPublishSpec is the per-kind remainder of a terminal
// publish after decode, validation, and the Idempotency-Key check:
// how to stamp the trainer profile onto the payload, which columns
// to project, how to insert the row, and how to answer from it.
type terminalPublishSpec struct {
	publicationID string
	profileInput  publicTrainerProfileInput
	applyProfile  func(publicTrainerProfile) ([]byte, error)
	projections   terminalProjections
	insert        func(terminalPublishInsertArgs) (terminalPublicationRow, error)
	respond       func(terminalPublicationRow) (any, error)
}

func (s *Server) publishTerminal(w http.ResponseWriter, r *http.Request, opts terminalPublishOpts, validateFn func(rawBody []byte, key string) (terminalPublishSpec, error)) {
	p, rawBody, release, ok := s.terminalPublishPreamble(w, r, opts.bodyLimit, opts.upload)
	if !ok {
		return
	}
	defer release()
	spec, err := validateFn(rawBody, r.Header.Get("Idempotency-Key"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	requestHash := sha256.Sum256(rawBody)
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, spec.publicationID, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		profile, profileErr := publicTrainerProfileTx(ctx, tx, p.accountID, spec.profileInput)
		if profileErr != nil {
			return mutationReply{}, profileErr
		}
		existing, found, loadErr := loadTerminalPublicationTx(ctx, tx, spec.publicationID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if found {
			replayReply, handled, existErr := terminalExistingReply(existing, p, requestHash[:])
			if existErr != nil {
				return mutationReply{}, existErr
			}
			if handled {
				return replayReply, nil
			}
		}
		canonical, encErr := spec.applyProfile(profile)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		if len(canonical) > terminalPayloadMaxBytes {
			return mutationReply{}, payloadTooLargeError()
		}
		pub, insertErr := spec.insert(terminalPublishInsertArgs{
			ctx:           ctx,
			tx:            tx,
			p:             p,
			profile:       profile,
			canonical:     canonical,
			requestHash:   requestHash[:],
			publicationID: spec.publicationID,
			projections:   spec.projections,
		})
		if insertErr != nil {
			return mutationReply{}, insertErr
		}
		resp, respErr := spec.respond(pub)
		if respErr != nil {
			return mutationReply{}, respErr
		}
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		// writeOnce owns admission: a newDomainWrite must fit
		// both logical budgets (no receipt row is stored; this
		// domain row is the binding).
		return mutationReply{status: http.StatusCreated, body: body, newDomainWrite: true}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

func (s *Server) publishTerminalBox(w http.ResponseWriter, r *http.Request) {
	s.publishTerminal(w, r, terminalPublishOpts{bodyLimit: defaultBodyLimit}, s.terminalBoxPublishSpec)
}

func (s *Server) terminalBoxPublishSpec(rawBody []byte, key string) (terminalPublishSpec, error) {
	var req terminalBoxRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		return terminalPublishSpec{}, err
	}
	publicationID, profileInput, payload, err := validateTerminalBox(&req)
	if err != nil {
		return terminalPublishSpec{}, err
	}
	if key != publicationID {
		return terminalPublishSpec{}, invalidRequest("Idempotency-Key must equal publication_id")
	}
	return terminalPublishSpec{
		publicationID: publicationID,
		profileInput:  profileInput,
		applyProfile: func(profile publicTrainerProfile) ([]byte, error) {
			payload.Profile = profile
			return json.Marshal(payload)
		},
		projections: terminalProjections{
			boxName:   payload.BoxName,
			category:  &payload.Category,
			wallpaper: &payload.Wallpaper,
			compatibility: terminalCompatibility{
				RequiredCapabilities: payload.RequiredCapabilities,
			},
		},
		insert: func(args terminalPublishInsertArgs) (terminalPublicationRow, error) {
			return s.terminalInsertPublicationTx(args.ctx, args.tx, args.p, terminalKindBox, args.profile, args.canonical, args.requestHash, args.publicationID, args.projections)
		},
		respond: func(row terminalPublicationRow) (any, error) {
			return terminalBoxResponseFromRow(row)
		},
	}, nil
}

func (s *Server) publishTerminalDressUp(w http.ResponseWriter, r *http.Request) {
	s.publishTerminal(w, r, terminalPublishOpts{bodyLimit: defaultBodyLimit}, s.terminalDressUpPublishSpec)
}

func (s *Server) terminalDressUpPublishSpec(rawBody []byte, key string) (terminalPublishSpec, error) {
	var req terminalDressUpRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		return terminalPublishSpec{}, err
	}
	publicationID, profileInput, payload, err := validateTerminalDressUp(&req)
	if err != nil {
		return terminalPublishSpec{}, err
	}
	if key != publicationID {
		return terminalPublishSpec{}, invalidRequest("Idempotency-Key must equal publication_id")
	}
	return terminalPublishSpec{
		publicationID: publicationID,
		profileInput:  profileInput,
		applyProfile: func(profile publicTrainerProfile) ([]byte, error) {
			payload.Profile = profile
			return json.Marshal(payload)
		},
		projections: terminalProjections{
			species:  &payload.Composition.Species,
			backdrop: &payload.Composition.Backdrop,
			compatibility: terminalCompatibility{
				RequiredCapabilities: payload.RequiredCapabilities,
			},
		},
		insert: func(args terminalPublishInsertArgs) (terminalPublicationRow, error) {
			return s.terminalInsertPublicationTx(args.ctx, args.tx, args.p, terminalKindDressUp, args.profile, args.canonical, args.requestHash, args.publicationID, args.projections)
		},
		respond: func(row terminalPublicationRow) (any, error) {
			return terminalDressUpResponseFromRow(row)
		},
	}, nil
}

func (s *Server) publishTerminalVideo(w http.ResponseWriter, r *http.Request) {
	s.publishTerminal(w, r, terminalPublishOpts{bodyLimit: terminalVideoBodyMaxBytes, upload: true}, s.terminalVideoPublishSpec)
}

func (s *Server) terminalVideoPublishSpec(rawBody []byte, key string) (terminalPublishSpec, error) {
	var req terminalVideoRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		return terminalPublishSpec{}, err
	}
	publicationID, profileInput, payload, err := validateTerminalVideo(&req)
	if err != nil {
		return terminalPublishSpec{}, err
	}
	if key != publicationID {
		return terminalPublishSpec{}, invalidRequest("Idempotency-Key must equal publication_id")
	}
	simulation := payload.SimulationCapabilities
	engine := payload.Engine
	ruleset := payload.Ruleset
	return terminalPublishSpec{
		publicationID: publicationID,
		profileInput:  profileInput,
		applyProfile: func(profile publicTrainerProfile) ([]byte, error) {
			payload.Profile = profile
			return json.Marshal(payload)
		},
		projections: terminalProjections{
			facility:     payload.Facility,
			videoSpecies: payload.Species,
			compatibility: terminalCompatibility{
				RequiredCapabilities:   payload.RequiredCapabilities,
				SimulationCapabilities: simulation,
				Engine:                 &engine,
				Ruleset:                &ruleset,
			},
		},
		insert: func(args terminalPublishInsertArgs) (terminalPublicationRow, error) {
			var pub terminalPublicationRow
			var insertErr error
			for attempt := 0; attempt < 8; attempt++ {
				number, numErr := newTerminalVideoNumber()
				if numErr != nil {
					return terminalPublicationRow{}, numErr
				}
				// A colliding insert fails only that statement; the
				// retry keeps the whole publication in this one
				// transaction with a fresh number.
				projections := args.projections
				projections.videoNumber = number
				pub, insertErr = s.terminalInsertPublicationTx(args.ctx, args.tx, args.p, terminalKindVideo, args.profile, args.canonical, args.requestHash, args.publicationID, projections)
				if insertErr == nil {
					break
				}
				if !isTerminalVideoNumberCollision(insertErr) {
					return terminalPublicationRow{}, insertErr
				}
			}
			if insertErr != nil {
				return terminalPublicationRow{}, insertErr
			}
			return pub, nil
		},
		respond: func(row terminalPublicationRow) (any, error) {
			return terminalVideoResponseFromRow(row)
		},
	}, nil
}
