package artifactrun

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/featureflags"
)

// SettingMaxAccessMinutes is the instance setting with which an administrator
// bounds how long one run may use a person's documents, Apps and Designs. Not
// set (or 0) means no limit, the default.
const SettingMaxAccessMinutes = "runtime.agent_artifact_access_max_minutes"

// NoEnd is the stored end of a run without a time limit. The run's own end, its
// work item and its person's sign-in still close it.
var NoEnd = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// AccessEnd is until when run may use artifacts, counted from now. Only a run
// with a current work attempt goes without a fixed end: when its server dies,
// the attempt's lease runs out and the attempt stops being current. Any other
// run keeps the given bound. An unreadable limit counts as that bound too.
func AccessEnd(ctx context.Context, q featureflags.RowQuerier, run string, now time.Time, bound time.Duration) (time.Time, error) {
	var working bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM work_attempts a JOIN work_items w ON w.id=a.work_id AND w.generation=a.generation WHERE a.run_id=? AND a.ended_at IS NULL)`, run).Scan(&working); err != nil {
		return time.Time{}, err
	}
	if !working {
		return now.Add(bound), nil
	}
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key=?`, SettingMaxAccessMinutes).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return NoEnd, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return NoEnd, nil
	}
	minutes, err := strconv.ParseInt(value, 10, 32)
	switch {
	case err != nil || minutes < 0:
		return now.Add(bound), nil
	case minutes == 0:
		return NoEnd, nil
	}
	return now.Add(time.Duration(minutes) * time.Minute), nil
}
