package backup

// dropForkedVouching removes from a copy who vouches for its schedules and
// webhook keys. A person vouched for them in the source workspace only; the
// copy's schedules run without artifacts until somebody there saves them.
func dropForkedVouching(dump *DBDump) {
	for table, columns := range map[string][]string{
		"agents": {
			"schedule_set_by_user_id", "schedule_set_by_member_id", "schedule_set_at", "schedule_set_config_sha256",
			"webhook_secret_set_by_user_id", "webhook_secret_set_by_member_id", "webhook_secret_set_at", "webhook_secret_set_config_sha256",
		},
		"pipeline_schedules": {"creator_kind", "creator_user_id", "creator_member_id", "creator_set_at", "creator_setup_sha256"},
	} {
		for _, row := range dump.Tables[table] {
			for _, column := range columns {
				delete(row, column)
			}
		}
	}
}
