package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/store"
)

func TestCLITelemetryFunnelIssuesAndTrace(t *testing.T) {
	ts, _, db := startTestAOTAServerDB(t)
	now := time.Now()

	prod := store.Product{ID: "prd_clitel", Slug: "cli-tel", Name: "CLI Tel App", Published: true}
	vIOS := store.Variant{ID: "var_clitel", ProductID: prod.ID, Platform: "ios", Identifier: "com.example.clitel", Published: true}
	rel := store.Release{ID: "rel_clitel", VariantID: vIOS.ID, Version: "1.0.0", Build: 10, SizeBytes: 20 << 20}
	dev := store.IOSDevice{ID: "dev_clitel", UDID: "00008140-AABBCCDDEEFF0011", DeviceName: "Huxley iPad", Model: "iPad14,5", OSVersion: "18.2", AppleRegistered: true}
	for _, rec := range []any{&prod, &vIOS, &rel, &dev} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %T: %v", rec, err)
		}
	}

	sid := "ses_clitel_0001"
	events := []store.Event{
		{Type: "upload", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, Status: "ok", DurationMs: 4000, UA: "aota-cli/0.7.0", Extra: `{"upload_channel":"lan_cache","upload_source":"cli","storage_target":"lan_cache"}`, Ts: now.Add(-15 * time.Minute)},
		{Type: "visit", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, Status: "ok", Ts: now.Add(-10 * time.Minute)},
		{Type: "bind", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, Status: "ok", Ts: now.Add(-9 * time.Minute)},
		{Type: "udid.callback_ok", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, DeviceID: dev.ID, Status: "ok", DurationMs: 22000, Ts: now.Add(-8 * time.Minute)},
		{Type: "apple.register_ok", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, DeviceID: dev.ID, Status: "ok", DurationMs: 90000, Ts: now.Add(-6 * time.Minute)},
		{Type: "resign", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, DeviceID: dev.ID, Status: "ok", DurationMs: 14000, Ts: now.Add(-5 * time.Minute)},
		{Type: "install", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, DeviceID: dev.ID, Status: "ok", Ts: now.Add(-4 * time.Minute)},
		{Type: "manifest.fetch", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, DeviceID: dev.ID, Status: "ok", Ts: now.Add(-3*time.Minute - 55*time.Second)},
		{Type: "download", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, DeviceID: dev.ID, Status: "ok", Extra: `{"channel":"local"}`, Ts: now.Add(-3*time.Minute - 50*time.Second)},
		{Type: "install.issue_feedback", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: sid, DeviceID: dev.ID, Status: "feedback", ErrorCode: "unverified_app", Extra: `{"code":"unverified_app","note":"reinstall fixed it"}`, Ts: now.Add(-2 * time.Minute)},
		{Type: "page.blocked", ProductID: prod.ID, VariantID: vIOS.ID, ReleaseID: rel.ID, SessionID: "ses_clitel_0002", Status: "blocked", ErrorCode: "webview", Ts: now.Add(-1 * time.Minute)},
	}
	if err := db.Create(&events).Error; err != nil {
		t.Fatalf("seed events: %v", err)
	}

	baseArgs := []string{"--server", ts.URL, "--token", "test-admin-token"}
	jsonArgs := append([]string{"--json"}, baseArgs...)

	// 1. telemetry funnel --json
	code, env, _, stderr := runCLI(t, "", append(jsonArgs, "telemetry", "funnel", "--product", "cli-tel", "--days", "7")...)
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("telemetry funnel --json failed: code=%d stderr=%s", code, stderr)
	}
	data := env["data"].(map[string]any)
	win := data["window"].(map[string]any)
	if int(win["total_sessions"].(float64)) != 2 {
		t.Fatalf("expected 2 sessions, got %v", win)
	}

	// 2. telemetry funnel (human output)
	code, _, stdout, stderr := runCLI(t, "", append(baseArgs, "telemetry", "funnel", "--product", "cli-tel")...)
	if code != client.ExitOK {
		t.Fatalf("telemetry funnel human failed: code=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "page_view") || !strings.Contains(stdout, "admin_approval") {
		t.Fatalf("unexpected funnel output:\n%s", stdout)
	}

	// 3. telemetry issues --json & human
	code, env, _, stderr = runCLI(t, "", append(jsonArgs, "telemetry", "issues", "--days", "7")...)
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("telemetry issues failed: code=%d stderr=%s", code, stderr)
	}
	fb := env["data"].(map[string]any)["feedback"].(map[string]any)
	if int(fb["total"].(float64)) != 1 {
		t.Fatalf("expected 1 feedback, got %v", fb)
	}
	code, _, stdout, stderr = runCLI(t, "", append(baseArgs, "telemetry", "issues", "--days", "7")...)
	if code != client.ExitOK || !strings.Contains(stdout, "unverified_app") || !strings.Contains(stdout, "webview") {
		t.Fatalf("telemetry issues human failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}

	// 4. telemetry trace by --udid (--json & human)
	code, env, _, stderr = runCLI(t, "", append(jsonArgs, "telemetry", "trace", "--udid", dev.UDID)...)
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("telemetry trace failed: code=%d stderr=%s", code, stderr)
	}
	traceData := env["data"].(map[string]any)
	if int(traceData["total"].(float64)) != 9 {
		t.Fatalf("expected 9 traced events, got %v", traceData["total"])
	}
	code, _, stdout, stderr = runCLI(t, "", append(baseArgs, "telemetry", "trace", "--udid", dev.UDID)...)
	if code != client.ExitOK || !strings.Contains(stdout, "Huxley iPad") || !strings.Contains(stdout, "install.issue_feedback") {
		t.Fatalf("telemetry trace human failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}

	// 5. telemetry trace without selector -> ExitUsage
	code, _, _, _ = runCLI(t, "", append(jsonArgs, "telemetry", "trace")...)
	if code != client.ExitUsage {
		t.Fatalf("expected ExitUsage (%d), got %d", client.ExitUsage, code)
	}

	// 6. event list filtered by session & status
	code, env, _, stderr = runCLI(t, "", append(jsonArgs, "event", "list", "--session", sid, "--status", "feedback")...)
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("event list --session failed: code=%d stderr=%s", code, stderr)
	}
	evData := env["data"].(map[string]any)
	if int(evData["total"].(float64)) != 1 {
		t.Fatalf("expected 1 filtered feedback event, got %v", evData)
	}

	// 7. telemetry delivery --json & human
	code, env, _, stderr = runCLI(t, "", append(jsonArgs, "telemetry", "delivery", "--product", "cli-tel", "--days", "7")...)
	if code != client.ExitOK || env["ok"] != true {
		t.Fatalf("telemetry delivery --json failed: code=%d stderr=%s", code, stderr)
	}
	delData := env["data"].(map[string]any)["delivery"].(map[string]any)
	uploads := delData["uploads"].(map[string]any)
	downloads := delData["downloads"].(map[string]any)
	if int(uploads["total"].(float64)) != 1 || int(downloads["total"].(float64)) != 1 {
		t.Fatalf("expected 1 upload and 1 download in delivery telemetry, got uploads=%v downloads=%v", uploads, downloads)
	}
	code, _, stdout, stderr = runCLI(t, "", append(baseArgs, "telemetry", "delivery", "--product", "cli-tel")...)
	if code != client.ExitOK || !strings.Contains(stdout, "lan_cache") || !strings.Contains(stdout, "5.0 MB/s") || !strings.Contains(stdout, "4.0s") || !strings.Contains(stdout, "Default Download Sources") || !strings.Contains(stdout, "Actual Download Channels") {
		t.Fatalf("telemetry delivery human failed: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}
