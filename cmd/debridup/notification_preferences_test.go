package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setTestNotifications(t *testing.T, a *app, id, body string, want int) {
	t.Helper()
	req := authenticatedRequest(t, a, http.MethodPut, "/api/monitors/"+id+"/notifications")
	req.Body = io.NopCloser(strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	a.routes().ServeHTTP(response, req)
	if response.Code != want {
		t.Fatalf("notification preference status = %d, want %d: %s", response.Code, want, response.Body.String())
	}
}

func TestNotificationPreferenceMigration(t *testing.T) {
	a := testApp(t)
	ctx := context.Background()
	tx, err := a.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for version := 1; version <= 6; version++ {
		if err = applyMigration(ctx, tx, version); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(`INSERT INTO schema_migrations VALUES(?,1)`, version); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Exec(`INSERT INTO monitors(provider,name,created_at,updated_at) VALUES('torbox','Existing',1,1)`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = migrateDatabase(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	var enabled int
	if err = a.db.QueryRow(`SELECT notifications_enabled FROM monitors WHERE id=1`).Scan(&enabled); err != nil || enabled != 1 {
		t.Fatalf("existing preference = %d, err = %v", enabled, err)
	}
	setTestNotifications(t, a, "1", `{"enabled":false}`, 200)
	if err = migrateDatabase(ctx, a.db); err != nil {
		t.Fatal(err)
	}
	if err = a.db.QueryRow(`SELECT notifications_enabled FROM monitors WHERE id=1`).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatalf("saved preference after migration = %d, err = %v", enabled, err)
	}
	id := insertSyntheticMonitor(t, a.db, "realdebrid")
	if err = a.db.QueryRow(`SELECT notifications_enabled FROM monitors WHERE id=?`, id).Scan(&enabled); err != nil || enabled != 1 {
		t.Fatalf("new preference = %d, err = %v", enabled, err)
	}
}

func TestMonitorNotificationPreferencesAPI(t *testing.T) {
	a := &app{db: migratedTestDB(t)}
	insertSyntheticMonitor(t, a.db, "torbox")
	insertSyntheticMonitor(t, a.db, "realdebrid")
	// No run coordinator or provider client: saving preferences must not run checks.
	setTestNotifications(t, a, "1", `{"enabled":false}`, 200)
	for _, tc := range []struct {
		id, body string
		status   int
	}{
		{"1", `{}`, 400}, {"1", `{"enabled":null}`, 400}, {"1", `{"enabled":"false"}`, 400},
		{"1", `{"enabled":true,"unexpected":true}`, 400}, {"missing", `{"enabled":true}`, 400},
		{"0", `{"enabled":true}`, 400}, {"99", `{"enabled":true}`, 404},
	} {
		setTestNotifications(t, a, tc.id, tc.body, tc.status)
	}
	response := httptest.NewRecorder()
	a.routes().ServeHTTP(response, authenticatedRequest(t, a, http.MethodGet, "/api/monitors"))
	var monitors []struct {
		ID                   int64 `json:"id"`
		Enabled              bool  `json:"enabled"`
		NotificationsEnabled bool  `json:"notificationsEnabled"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &monitors); err != nil || response.Code != 200 || len(monitors) != 2 {
		t.Fatalf("monitor response = %s, err = %v", response.Body.String(), err)
	}
	if monitors[0].NotificationsEnabled || !monitors[1].NotificationsEnabled || !monitors[0].Enabled {
		t.Fatalf("notification preference affected another monitor or paused checks: %+v", monitors)
	}
	response = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/monitors/1/notifications", strings.NewReader(`{"enabled":true}`))
	req.Header.Set("Content-Type", "application/json")
	a.routes().ServeHTTP(response, req)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", response.Code)
	}
}

func TestMutedProviderStillRecordsIncidents(t *testing.T) {
	a := &app{db: migratedTestDB(t)}
	insertSyntheticMonitor(t, a.db, "torbox")
	insertSyntheticMonitor(t, a.db, "realdebrid")
	if _, err := a.db.Exec(`INSERT INTO notification_channels(kind,enabled,updated_at) VALUES('ntfy',1,1)`); err != nil {
		t.Fatal(err)
	}
	setTestNotifications(t, a, "1", `{"enabled":false}`, 200)
	for _, id := range []int64{1, 2} {
		m, err := a.monitorByID(id)
		if err != nil {
			t.Fatal(err)
		}
		m.FailureThreshold, m.RecoveryThreshold = 1, 1
		for n, state := range []string{"outage", stateDegraded, stateHealthy} {
			_, err = a.recordResult(m, "authenticated", checkResult{State: state, CheckedAt: time.Now().Add(time.Duration(n) * time.Second)})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM check_results`:                                                                     6,
		`SELECT COUNT(*) FROM incidents WHERE resolved_at IS NOT NULL`:                                           2,
		`SELECT COUNT(*) FROM incident_events`:                                                                   6,
		`SELECT COUNT(*) FROM notification_outbox o JOIN incidents i ON i.id=o.incident_id WHERE i.monitor_id=1`: 0,
		`SELECT COUNT(*) FROM notification_outbox o JOIN incidents i ON i.id=o.incident_id WHERE i.monitor_id=2`: 3,
	} {
		var got int
		if err := a.db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, want %d, err = %v", query, got, want, err)
		}
	}
	setTestNotifications(t, a, "1", `{"enabled":true}`, 200)
	a.enqueueNotification(1, "opened", "TorBox", stateHealthy, "outage", "Down", time.Now())
	if _, err := a.db.Exec(`UPDATE notification_channels SET enabled=0`); err != nil {
		t.Fatal(err)
	}
	a.enqueueNotification(1, "recovered", "TorBox", "outage", stateHealthy, "Up", time.Now())
	var got int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM notification_outbox WHERE incident_id=1`).Scan(&got); err != nil || got != 1 {
		t.Fatalf("reenabled/global preference count = %d, err = %v", got, err)
	}
}

func TestMutingCancelsQueuedAlertsAndLoadedJobs(t *testing.T) {
	a := &app{db: migratedTestDB(t)}
	insertSyntheticMonitor(t, a.db, "torbox")
	insertSyntheticMonitor(t, a.db, "realdebrid")
	for _, query := range []string{
		`INSERT INTO notification_channels(id,kind,enabled,updated_at) VALUES(1,'ntfy',1,1)`,
		`INSERT INTO incidents(id,monitor_id,opened_at,detected_at,initial_state,latest_state) VALUES(1,1,1,1,'outage','outage'),(2,2,1,1,'outage','outage')`,
		`INSERT INTO notification_outbox(channel_id,incident_id,event_type,payload,status,next_attempt_at) VALUES(1,1,'opened','{}','pending',1),(1,1,'state_changed','{}','retry',1),(1,1,'opened','{}','delivered',1),(1,2,'opened','{}','pending',1)`,
	} {
		if _, err := a.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	setTestNotifications(t, a, "1", `{"enabled":false}`, 200)
	// Simulate a job loaded before the preference changed. Nil client/key
	// ensures an accidental attempt to decrypt/send cannot silently pass.
	a.deliverNtfy(1)
	setTestNotifications(t, a, "1", `{"enabled":true}`, 200)
	for query, want := range map[string]int{
		`SELECT COUNT(*) FROM notification_outbox WHERE status='cancelled'`:                 2,
		`SELECT COUNT(*) FROM notification_outbox WHERE status='delivered'`:                 1,
		`SELECT COUNT(*) FROM notification_outbox WHERE status='pending' AND incident_id=2`: 1,
	} {
		var got int
		if err := a.db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %d, want %d, err = %v", query, got, want, err)
		}
	}
}

func TestNotificationDeliveryHonorsSavedPreferences(t *testing.T) {
	for _, mode := range []string{"enabled", "provider-muted", "channel-disabled", "cancelled", "muted-during-failed-send"} {
		t.Run(mode, func(t *testing.T) {
			a := &app{db: migratedTestDB(t), key: []byte(strings.Repeat("k", 32))}
			insertSyntheticMonitor(t, a.db, "torbox")
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if mode == "muted-during-failed-send" {
					// Cancellation must survive an already-started request failing.
					if _, err := a.db.Exec(`UPDATE notification_outbox SET status='cancelled' WHERE id=1`); err != nil {
						t.Error(err)
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			defer server.Close()
			a.client = server.Client()
			nonce, ciphertext, err := a.encrypt([]byte(server.URL+"/test-topic"), "channel:ntfy")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = a.db.Exec(`INSERT INTO notification_channels(id,kind,enabled,nonce,ciphertext,updated_at) VALUES(1,'ntfy',1,?,?,1)`, nonce, ciphertext); err != nil {
				t.Fatal(err)
			}
			if _, err = a.db.Exec(`INSERT INTO incidents(id,monitor_id,opened_at,detected_at,initial_state,latest_state) VALUES(1,1,1,1,'outage','outage')`); err != nil {
				t.Fatal(err)
			}
			a.enqueueNotification(1, "opened", "TorBox", stateHealthy, "outage", "Down", time.Now())
			switch mode {
			case "provider-muted":
				_, err = a.db.Exec(`UPDATE monitors SET notifications_enabled=0`)
			case "channel-disabled":
				_, err = a.db.Exec(`UPDATE notification_channels SET enabled=0`)
			case "cancelled":
				_, err = a.db.Exec(`UPDATE notification_outbox SET status='cancelled'`)
			}
			if err != nil {
				t.Fatal(err)
			}
			a.deliverNotifications()
			wantCalls := int32(0)
			if mode == "enabled" || mode == "muted-during-failed-send" {
				wantCalls = 1
			}
			if got := calls.Load(); got != wantCalls {
				t.Fatalf("delivery calls = %d, want %d", got, wantCalls)
			}
			var status string
			if err = a.db.QueryRow(`SELECT status FROM notification_outbox WHERE id=1`).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if mode == "enabled" && status != "delivered" {
				t.Fatalf("status = %s", status)
			}
			if (mode == "cancelled" || mode == "muted-during-failed-send") && status != "cancelled" {
				t.Fatalf("cancellation lost: %s", status)
			}
		})
	}
}

func TestTopicChangesDuringDeliveryBatch(t *testing.T) {
	a := &app{db: migratedTestDB(t), key: []byte(strings.Repeat("k", 32))}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "/new"
		if calls.Add(1) == 1 {
			want = "/old"
			nonce, ciphertext, err := a.encrypt([]byte("http://"+r.Host+"/new"), "channel:ntfy")
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = a.db.Exec("UPDATE notification_channels SET nonce=?,ciphertext=?", nonce, ciphertext); err != nil {
				t.Error(err)
			}
		}
		if r.URL.Path != want {
			t.Errorf("sent to %s, want %s", r.URL.Path, want)
		}
	}))
	defer server.Close()
	a.client = server.Client()
	nonce, ciphertext, err := a.encrypt([]byte(server.URL+"/old"), "channel:ntfy")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec("INSERT INTO notification_channels(id,kind,enabled,nonce,ciphertext,updated_at) VALUES(1,'ntfy',1,?,?,1)", nonce, ciphertext); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec("INSERT INTO notification_outbox(channel_id,event_type,payload,next_attempt_at) VALUES(1,'opened','{}',1),(1,'recovered','{}',1)"); err != nil {
		t.Fatal(err)
	}
	a.deliverNotifications()
	if calls.Load() != 2 {
		t.Fatalf("got %d sends, want 2", calls.Load())
	}
}
