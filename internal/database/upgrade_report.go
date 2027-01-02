package database

import (
	"context"
	"database/sql"
	"errors"
)

// UpgradeReport is repeatable. Only aggregate observations survive the
// upgrade. Current counts are deliberately separate from historical facts.
type UpgradeReport struct {
	Choices []UpgradeChoiceResult `json:"choices"`
	Current []UpgradeFinding      `json:"current"`
}
type UpgradeChoiceResult struct {
	Code      string `json:"code"`
	Preserved int64  `json:"preserved"`
	Changed   int64  `json:"changed"`
	Action    string `json:"action"`
}

var errUpgradeReport = errors.New("cannot read the upgrade report. Check that the upgrade finished and retry")

func ReadUpgradeReport(ctx context.Context, db *sql.DB) (UpgradeReport, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return UpgradeReport{}, errUpgradeReport
	}
	defer tx.Rollback()
	r := UpgradeReport{Choices: []UpgradeChoiceResult{}, Current: []UpgradeFinding{}}
	for _, q := range []struct {
		version      int
		code, action string
	}{
		{documentCapVersion, "document_limit", "Review the saved limit with crewship workspace artifact-policy show before changing it."},
		{craftSkillVersion, "craft_skill", "Agents newly assigned the bundled Craft skill. " + craftAssignmentAction},
		{craftToolsVersion, "craft_tools", "Review the Craft agent tool flags and workspace overrides before enabling them."},
		{deckToolsVersion, "deck_tools", "Review the DeckCraft agent tools flag before enabling it."},
		{dashboardVersion, "dashboard_data", "Review the Dashboard data flag and interactive settings."},
		{agentAccessVersion, "agent_access", "Review the artifact agent access modes flag before enabling it."},
	} {
		item := UpgradeChoiceResult{Code: q.code, Action: q.action}
		err := tx.QueryRowContext(ctx, "SELECT preserved,changed FROM rc5_upgrade_report WHERE version=?", q.version).Scan(&item.Preserved, &item.Changed)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return UpgradeReport{}, errUpgradeReport
		}
		r.Choices = append(r.Choices, item)
	}
	for _, q := range upgradeWarnings {
		query := q.query
		action := q.action
		switch q.code {
		case "agent_schedules", "routine_schedules", "agent_webhooks":
			query += unconfirmedAutomation(q.code)
		case "unsaved_document_limit":
			action = "Without a saved policy the current limit is 25 documents per chat run. Review access and lower it with crewship workspace artifact-policy set --chat-run-create-limit 3 and the reviewed version, switch and crews."
		case "invalid_credential_links", "email_collisions":
		default:
			continue
		}
		var n int64
		if err := tx.QueryRowContext(ctx, query).Scan(&n); err != nil {
			return UpgradeReport{}, errUpgradeReport
		}
		if n > 0 {
			r.Current = append(r.Current, UpgradeFinding{Code: q.code, Severity: "warning", Count: n, Action: action})
		}
	}
	return r, nil
}
