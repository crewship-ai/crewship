package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftengine"
)

// CraftWordIdentity is what a Word document stores about the version that wrote
// it. Only that version opens the document.
type CraftWordIdentity struct{ EngineRevision, EngineSHA256, EditorBundle string }

// CraftEarlierWordInstall makes the Word version with this identity available
// and returns its profile; ErrCraftWordNotPublished when no release has it.
type CraftEarlierWordInstall func(ctx context.Context, want CraftWordIdentity) (CraftNativeDocumentProfile, error)

// ErrCraftWordNotPublished: no release this server knows has that Word version,
// so trying again cannot help.
var ErrCraftWordNotPublished = errors.New("no known release has this Word version")

// qualifyRetainedWord checks an earlier Word version exactly like a current one.
func qualifyRetainedWord(p CraftNativeDocumentProfile) (qualifiedNativeDocumentProfile, error) {
	if p.Application != craftapps.Word || !p.Bundled || p.CompatEditors != "" {
		return qualifiedNativeDocumentProfile{}, errors.New("not a released Word version")
	}
	apps, profiles, err := qualifyCraftNativeProfiles(map[string]CraftNativeDocumentProfile{craftapps.Word: p}, nil)
	if err != nil {
		return qualifiedNativeDocumentProfile{}, err
	}
	return qualifiedNativeDocumentProfile{application: apps[craftapps.Word], profile: profiles[craftapps.Word]}, nil
}

// addRetainedWord serves an earlier Word version from now on, for exactly the
// documents that need want.
func (d *craftNativeDocumentsHTTP) addRetainedWord(want craftNativeDocumentPin, p CraftNativeDocumentProfile) error {
	q, err := qualifyRetainedWord(p)
	if err != nil {
		return err
	}
	if q.application.documentPin() != want {
		return errors.New("the package is another Word version than the documents need")
	}
	d.mu.Lock()
	if _, here := d.retainedWord[want]; !here {
		if d.wordFallback == nil && len(d.retainedWord) == 1 {
			for only := range d.retainedWord {
				d.wordFallback = &only
			}
		}
		d.retainedWord[want] = q
	}
	d.mu.Unlock()
	craftengine.Warm(q.profile.Engine)
	return nil
}

// missingWords are the Word versions documents of this server need and it does
// not have.
func (d *craftNativeDocumentsHTTP) missingWords(ctx context.Context, db *sql.DB) ([]craftNativeDocumentPin, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT engine_revision,engine_sha256,editor_bundle
		FROM craft_native_documents WHERE application_id='wordcraft' ORDER BY 1,2,3`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var missing []craftNativeDocumentPin
	for rows.Next() {
		var pin craftNativeDocumentPin
		if err := rows.Scan(&pin.revision, &pin.sha256, &pin.bundle); err != nil {
			return nil, err
		}
		if _, ok := d.resolveDocument(craftapps.Word, pin); !ok {
			missing = append(missing, pin)
		}
	}
	return missing, rows.Err()
}

// craftEarlierWordWait bounds the wait for engines being prepared before an
// earlier Word version is added; after it the round is tried again later.
const craftEarlierWordWait = 15 * time.Minute

// enginesPrepared waits until no engine of this server is being prepared, so
// that an earlier Word never adds its memory to that of another preparation.
func (d *craftNativeDocumentsHTTP) enginesPrepared(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(craftengine.Background(ctx), craftEarlierWordWait)
	defer cancel()
	for _, engine := range d.startupEngines(nil) {
		if err := craftengine.WaitPrepared(ctx, engine, craftEarlierWordWait); err != nil {
			return err
		}
	}
	return nil
}

// addEarlierWords adds, one after another, the earlier Word versions documents
// need, and reports whether to try again later. It runs in the background only.
// A version that cannot be added holds up nothing else.
func (h *CraftAppsAdminHandler) addEarlierWords(ctx context.Context) bool {
	install, d := h.r.craftNativeHTTPConfig.InstallEarlierWord, h.r.craftNativeDocuments
	if install == nil || d == nil || h.r.craftNativeStartupErr != nil || ctx.Err() != nil {
		return false
	}
	s, err := h.policy().Get(ctx, h.r.db, craftapps.Word)
	if err != nil {
		h.r.logger.Warn("Word setting unreadable; earlier Word versions are added later", "error", err)
		return true
	}
	if s.Desired != craftapps.Enabled {
		return false
	}
	missing, err := d.missingWords(ctx, h.r.db)
	if err != nil {
		h.r.logger.Warn("could not read which Word versions documents need; tried again later", "error", err)
		return true
	}
	retry := false
	for _, pin := range missing {
		err := h.addEarlierWord(ctx, install, pin)
		if err == nil {
			h.earlierWordFailure(pin, "")
			h.r.logger.Info("earlier Word version added for existing documents", "engine_revision", pin.revision)
			continue
		}
		why := "earlier Word version could not be added; documents written with it stay closed"
		about := []any{"engine_revision", pin.revision, "editor_bundle", pin.bundle}
		if !errors.Is(err, ErrCraftWordNotPublished) {
			retry = true
			about = append(about, "error", err)
		} else if h.component(craftapps.Word).Available {
			why = "documents need a Word version no known release has"
		} else {
			// Most likely the current version: it is no earlier one, and its own
			// installation is what is tried again.
			why = "documents need a Word version that has not been downloaded"
		}
		level := slog.LevelWarn
		if !h.earlierWordFailure(pin, why) {
			level = slog.LevelDebug // said once; an offline server retries for as long as it runs
		}
		h.r.logger.Log(ctx, level, why, about...)
	}
	return retry
}

// earlierWordFailure records why pin could not be added ("" when it was) and
// reports whether that is new.
func (h *CraftAppsAdminHandler) earlierWordFailure(pin craftNativeDocumentPin, why string) bool {
	h.r.craftComponentsMu.Lock()
	defer h.r.craftComponentsMu.Unlock()
	if why == "" {
		delete(h.r.craftEarlierWordFailed, pin)
		return false
	}
	if h.r.craftEarlierWordFailed == nil {
		h.r.craftEarlierWordFailed = map[craftNativeDocumentPin]string{}
	}
	changed := h.r.craftEarlierWordFailed[pin] != why
	h.r.craftEarlierWordFailed[pin] = why
	return changed
}

func (h *CraftAppsAdminHandler) addEarlierWord(ctx context.Context, install CraftEarlierWordInstall, pin craftNativeDocumentPin) error {
	done := beginBackgroundWork()
	defer done()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := h.r.craftNativeDocuments.enginesPrepared(ctx); err != nil {
		return err
	}
	p, err := install(ctx, CraftWordIdentity{EngineRevision: pin.revision, EngineSHA256: pin.sha256, EditorBundle: pin.bundle})
	if err != nil {
		return err
	}
	return h.r.craftNativeDocuments.addRetainedWord(pin, p)
}
