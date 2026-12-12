package server

import (
	"context"
	"database/sql"
	"syscall"
)

// physicalReserveBytes is kept free on the data filesystem for
// WAL growth, small terminal transactions, and recovery work.
// It is a floor, not a disk-size assumption: logical budgets
// must still be sized against the measured filesystem, and
// backup staging/cache/restore headroom is budgeted outside the
// application (see docs/deployment.md and docs/backup-and-recovery.md).
const physicalReserveBytes = 32 << 20

// emergencyReserveBytes is the smaller floor account recovery
// (which revokes every old device and issues one new row) may
// dip into. Essential revocation and terminal trade transitions
// are never reserve-gated at all.
const emergencyReserveBytes = 4 << 20

// metadataGrowthHeadroom is the conservative worst-case growth
// of one small identity/metadata row set (account+device,
// pairing, friend edge, playthrough) including index and WAL
// slack, charged on top of the reserve for discretionary growth.
const metadataGrowthHeadroom = 1 << 20

func spaceWithinReserve(freeBytes, reserveBytes int64) bool {
	return freeBytes >= reserveBytes
}

func (s *Server) physicalFreeBytes() (int64, error) {
	if s.freeSpace != nil {
		return s.freeSpace()
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(s.cfg.DataDir, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}

// checkPhysicalReserveFor refuses discretionary persistent growth
// unless the data filesystem holds the reserve plus the given
// worst-case growth headroom for this operation. It is the common
// admission predicate for new accounts/devices/pairings, friend
// edges, playthrough identities, save versions, and trade
// reservations/offers.
func (s *Server) checkPhysicalReserveFor(headroom int64) error {
	if s == nil || (s.freeSpace == nil && s.cfg.DataDir == "") {
		return nil
	}
	free, err := s.physicalFreeBytes()
	if err != nil {
		return err
	}
	if !spaceWithinReserve(free, physicalReserveBytes+headroom) {
		return quotaError("storage reserve reached")
	}
	return nil
}

func (s *Server) checkPhysicalReserve() error {
	return s.checkPhysicalReserveFor(0)
}

// checkEmergencyReserve applies only the small emergency floor.
// Account recovery uses it deliberately: replacing credentials
// must stay possible below the discretionary reserve, but never
// on a filesystem with effectively nothing left.
func (s *Server) checkEmergencyReserve() error {
	if s == nil || (s.freeSpace == nil && s.cfg.DataDir == "") {
		return nil
	}
	free, err := s.physicalFreeBytes()
	if err != nil {
		return err
	}
	if !spaceWithinReserve(free, emergencyReserveBytes) {
		return quotaError("storage reserve reached")
	}
	return nil
}

// maxAccountItems caps the items counted for one account in the
// shared aggregate.
const maxAccountItems = 16384

// domainItemCountsTx sums the item count of every charged domain
// for one account and globally: one item per row in each charged
// table. It is the single aggregate the quota check and admission
// projections compare with the account cap and the configured
// item budget.
func domainItemCountsTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	var accountItems, globalItems int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM save_versions WHERE account_id = ?", accountID).Scan(&accountItems); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM save_versions").Scan(&globalItems); err != nil {
		return 0, 0, err
	}
	counters := []func(context.Context, *sql.Tx, string) (int64, int64, error){
		tradeItemCountsTx,
		giftItemCountsTx,
		gtsItemCountsTx,
		terminalItemCountsTx,
		towerItemCountsTx,
		mutationReceiptItemCountsTx,
	}
	for _, counter := range counters {
		account, global, err := counter(ctx, tx, accountID)
		if err != nil {
			return 0, 0, err
		}
		accountItems += account
		globalItems += global
	}
	return accountItems, globalItems, nil
}

func (s *Server) checkQuotasTx(ctx context.Context, tx *sql.Tx, accountID string, budget int64) error {
	// Physical admission: never let logical item counts consume the
	// reserve needed for WAL, terminal transactions, and
	// recovery on a small shared filesystem.
	if err := s.checkPhysicalReserve(); err != nil {
		return err
	}
	accountItems, globalItems, err := domainItemCountsTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if accountItems > maxAccountItems {
		return quotaError("account item limit reached")
	}
	if globalItems > budget {
		return quotaError("item budget reached")
	}
	return nil
}
