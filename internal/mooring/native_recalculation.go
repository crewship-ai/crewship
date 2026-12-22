package mooring

import (
	"context"
	"database/sql"
	"errors"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

// RecalculationActor is the author of a version the server wrote to fill in
// formula results. No person or agent changed the Sheet.
const RecalculationActor = "system:recalculation"

// SaveRecalculated publishes a workbook whose formula results the server
// calculated from version base. It is the server's own write: nobody's rights
// are used, so the caller must pass only a file made from that version. It
// never replaces a newer version (artifacts.ErrVersionConflict) and never
// interrupts somebody who is editing (ErrEditLeaseBusy).
func (s *NativeStore) SaveRecalculated(ctx context.Context, scope EditLeaseScope, base int64, workbook []byte, message string, record NativeRecord) (artifacts.VersionReceipt, error) {
	if err := s.ready(); err != nil {
		return artifacts.VersionReceipt{}, err
	}
	if !s.workbookStore() || base <= 0 {
		return artifacts.VersionReceipt{}, ErrNativeProfile
	}
	b, err := s.candidate(ctx, workbook)
	if err != nil {
		return artifacts.VersionReceipt{}, err
	}
	request := s.manifest(base, b)
	request.Message = message
	request.Record = record.of(b)
	return s.versions.Apply(ctx, nativeVersionKey(scope), request, func(ctx context.Context, tx *sql.Tx) (string, error) {
		return RecalculationActor, s.recalculable(ctx, tx, scope)
	})
}

// CheckRecalculation says before a long calculation whether SaveRecalculated
// would be refused now, for example because somebody is editing.
func (s *NativeStore) CheckRecalculation(ctx context.Context, scope EditLeaseScope) error {
	if err := s.ready(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return s.recalculable(ctx, tx, scope)
}

func (s *NativeStore) recalculable(ctx context.Context, tx *sql.Tx, scope EditLeaseScope) error {
	if err := s.profile(ctx, tx, scope); err != nil {
		return err
	}
	held, boot, expires, err := editLeaseRow(ctx, tx, scope)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	nowBoot, now, err := s.config.Leases.clock()
	if err != nil {
		return err
	}
	if editLeaseLive(held, boot, expires, nowBoot, now) {
		return ErrEditLeaseBusy
	}
	return nil
}
