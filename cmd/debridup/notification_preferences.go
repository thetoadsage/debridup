package main

import (
	"net/http"
	"time"
)

// Notification preferences are independent of monitoring configuration, so
// changing them never schedules a provider request or touches credentials.
func (a *app) putMonitorNotifications(w http.ResponseWriter, r *http.Request) {
	id, err := monitorID(r)
	if err != nil || id <= 0 {
		writeJSON(w, 400, map[string]string{"error": "invalid monitor id"})
		return
	}
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Enabled == nil {
		writeJSON(w, 400, map[string]string{"error": "enabled is required"})
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save notification preference"})
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(r.Context(), `UPDATE monitors SET notifications_enabled=?,updated_at=? WHERE id=?`, boolInt(*in.Enabled), time.Now().Unix(), id)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save notification preference"})
		return
	}
	updated, err := result.RowsAffected()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save notification preference"})
		return
	}
	if updated == 0 {
		writeJSON(w, 404, map[string]string{"error": "monitor not found"})
		return
	}
	if !*in.Enabled {
		// Do not replay old alerts if this provider is enabled again later.
		_, err = tx.ExecContext(r.Context(), `UPDATE notification_outbox SET status='cancelled'
			WHERE status IN ('pending','retry') AND incident_id IN (SELECT id FROM incidents WHERE monitor_id=?)`, id)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not save notification preference"})
			return
		}
	}
	if err = tx.Commit(); err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save notification preference"})
		return
	}
	writeJSON(w, 200, map[string]bool{"enabled": *in.Enabled})
}
