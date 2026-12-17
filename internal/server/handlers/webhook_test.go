package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

// TestWebhookNotifierBatchesAndSigns covers the quiet-period batching, the
// restart-safe cursor, retry on failure, and both payload signatures.
func TestWebhookNotifierBatchesAndSigns(t *testing.T) {
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "aota.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"

	var mu sync.Mutex
	var bodies []string
	status, dingErr := http.StatusOK, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Query().Get("access_token") == "tok" { // DingTalk
			ts, sign := r.URL.Query().Get("timestamp"), r.URL.Query().Get("sign")
			mac := hmac.New(sha256.New, []byte("SECding"))
			mac.Write([]byte(ts + "\n" + "SECding"))
			if sign != base64.StdEncoding.EncodeToString(mac.Sum(nil)) {
				t.Errorf("bad DingTalk sign %q", sign)
			}
			_, _ = fmt.Fprintf(w, `{"errcode":%d,"errmsg":"x"}`, dingErr)
		} else {
			mac := hmac.New(sha256.New, []byte("jsonsecret"))
			mac.Write(body)
			if got := r.Header.Get("X-AOTA-Signature"); got != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
				t.Errorf("bad JSON signature %q", got)
			}
			w.WriteHeader(status)
		}
		bodies = append(bodies, string(body))
	}))
	defer srv.Close()

	base := time.Now().Add(-time.Hour)
	product := store.Product{ID: "prd_1", Slug: "islate", Name: "iSlate", Published: true}
	variants := []store.Variant{
		{ID: "var_ios", ProductID: "prd_1", Platform: "ios", Published: true},
		{ID: "var_and", ProductID: "prd_1", Platform: "android", Published: true},
		{ID: "var_win", ProductID: "prd_1", Platform: "windows", Published: false},
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Create(&product).Error)
	must(db.Create(&variants).Error)
	// Variant.Published defaults to true in the schema, so a false literal is not inserted.
	must(db.Model(&store.Variant{}).Where("id = ?", "var_win").Update("published", false).Error)
	must(db.Create(&store.ProductWebhook{ProductID: "prd_1", Kind: "json", URL: srv.URL + "/hook", Secret: "jsonsecret", NotifiedAt: base}).Error)
	addRelease := func(id, variant string, at time.Duration) {
		must(db.Create(&store.Release{ID: id, VariantID: variant, Version: "0.2.0", Build: 65, Changelog: "- 修复同步\n- 新图标", CreatedAt: base.Add(at)}).Error)
	}
	addRelease("rel_a", "var_ios", time.Minute)
	addRelease("rel_b", "var_and", 2*time.Minute)
	addRelease("rel_c", "var_win", 150*time.Second)

	n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}
	ctx := context.Background()
	sent := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), bodies...) }
	reply := func(httpStatus, errcode int) { mu.Lock(); status, dingErr = httpStatus, errcode; mu.Unlock() }

	n.deliverPending(ctx, base.Add(3*time.Minute)) // newest upload is 30s old: still waiting
	if len(sent()) != 0 {
		t.Fatalf("sent during quiet period: %v", sent())
	}

	reply(http.StatusInternalServerError, 0)
	n.deliverPending(ctx, base.Add(5*time.Minute))
	if len(sent()) != 1 || n.retry["prd_1"].failures != 1 {
		t.Fatalf("expected one failed attempt, got %d bodies, retry %+v", len(sent()), n.retry["prd_1"])
	}
	n.deliverPending(ctx, base.Add(5*time.Minute+30*time.Second)) // backing off
	if len(sent()) != 1 {
		t.Fatal("retried before the backoff elapsed")
	}

	reply(http.StatusOK, 0)
	n.deliverPending(ctx, base.Add(7*time.Minute))
	got := sent()
	if len(got) != 2 {
		t.Fatalf("expected the retry to send, got %d bodies", len(got))
	}
	var pl webhookPayload
	must(json.Unmarshal([]byte(got[1]), &pl))
	if pl.Event != webhookEventRelease || len(pl.Releases) != 2 || pl.Releases[0].ID != "rel_a" || pl.Releases[1].ID != "rel_b" {
		t.Fatalf("unexpected batch: %+v", pl)
	}
	if pl.Releases[1].DownloadURL != "https://ota.example.com/d/rel_b" || pl.Product.URL != "https://ota.example.com/products/islate" {
		t.Fatalf("unexpected URLs: %+v", pl)
	}

	n.deliverPending(ctx, base.Add(10*time.Minute)) // cursor moved past the unpublished release too
	if len(sent()) != 2 {
		t.Fatal("announced the same releases twice")
	}

	// DingTalk: one release, signed URL, errcode checked.
	must(db.Model(&store.ProductWebhook{}).Where("product_id = ?", "prd_1").Updates(map[string]any{
		"kind": "dingtalk", "url": srv.URL + "/robot/send?access_token=tok", "secret": "SECding",
	}).Error)
	addRelease("rel_d", "var_ios", 11*time.Minute)
	reply(http.StatusOK, 310000)
	n.deliverPending(ctx, base.Add(14*time.Minute))
	if n.retry["prd_1"].failures != 1 {
		t.Fatalf("DingTalk errcode not treated as failure: %+v", n.retry["prd_1"])
	}
	reply(http.StatusOK, 0)
	n.deliverPending(ctx, base.Add(16*time.Minute))
	got = sent()
	if len(got) != 4 {
		t.Fatalf("expected DingTalk delivery, got %d bodies", len(got))
	}
	var msg struct {
		MsgType    string `json:"msgtype"`
		ActionCard struct {
			Title, Text, BtnOrientation string
			Btns                        []struct{ Title, ActionURL string }
		} `json:"actionCard"`
	}
	must(json.Unmarshal([]byte(got[3]), &msg))
	card := msg.ActionCard
	if msg.MsgType != "actionCard" || !strings.Contains(card.Title, "iSlate 新版本 0.2.0") ||
		!strings.Contains(card.Text, "- 修复同步\n- 新图标") || len(card.Btns) != 2 || card.BtnOrientation != "1" ||
		!strings.Contains(card.Text, "· [安装](https://ota.example.com/products/islate?r=rel_d&variant=var_ios)") ||
		card.Btns[0].Title != "iOS 安装" ||
		card.Btns[0].ActionURL != "dingtalk://dingtalkclient/page/link?url="+url.QueryEscape("https://ota.example.com/products/islate?r=rel_d&variant=var_ios")+"&pc_slide=false" ||
		card.Btns[1].Title != "打开安装页" ||
		card.Btns[1].ActionURL != "dingtalk://dingtalkclient/page/link?url=https%3A%2F%2Fota.example.com%2Fproducts%2Fislate&pc_slide=false" {
		t.Fatalf("unexpected DingTalk card: %+v", msg)
	}
	if _, failing := n.retry["prd_1"]; failing {
		t.Fatal("retry state not cleared after success")
	}
}

func TestNotifyPendingDeviceDualChannels(t *testing.T) {
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "aota.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"

	var mu sync.Mutex
	received := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received[r.URL.Path] = append(received[r.URL.Path], string(body))
		mu.Unlock()
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer srv.Close()

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Create(&store.Product{ID: "prd_islate", Slug: "islate", Name: "iSlate", Published: true}).Error)
	must(db.Create(&store.Variant{ID: "var_islate", ProductID: "prd_islate", Platform: "ios", Published: true}).Error)
	must(db.Create(&store.Product{ID: "prd_cine", Slug: "cinenote", Name: "CineNote", Published: true}).Error)
	must(db.Create(&store.Variant{ID: "var_cine", ProductID: "prd_cine", Platform: "ios", Published: true}).Error)

	must(db.Create(&store.AdminWebhook{ID: adminDeviceWebhookID, Kind: "dingtalk", URL: srv.URL + "/admin-bot?access_token=a", Secret: "SECadmin"}).Error)
	must(db.Create(&store.ProductWebhook{ProductID: "prd_islate", Kind: "dingtalk", URL: srv.URL + "/prod-bot?access_token=p", Secret: "SECprod", NotifiedAt: time.Now()}).Error)

	dev := store.IOSDevice{ID: "dev_1", UDID: "00008140-0011223344556677", DeviceName: "张三的 iPhone", Model: "iPhone17,1", OSVersion: "18.2"}
	notifyPendingDevice(db, cfg, "var_islate", dev)

	mu.Lock()
	adminMsgs := append([]string(nil), received["/admin-bot"]...)
	prodMsgs := append([]string(nil), received["/prod-bot"]...)
	mu.Unlock()

	if len(adminMsgs) != 1 || len(prodMsgs) != 1 {
		t.Fatalf("expected 1 admin + 1 product message, got admin=%d prod=%d", len(adminMsgs), len(prodMsgs))
	}

	var adminCard struct {
		MsgType    string `json:"msgtype"`
		ActionCard struct {
			Title, Text string
			Btns        []struct{ Title, ActionURL string }
		} `json:"actionCard"`
	}
	must(json.Unmarshal([]byte(adminMsgs[0]), &adminCard))
	if adminCard.MsgType != "actionCard" || !strings.Contains(adminCard.ActionCard.Title, "iSlate 有新设备待登记") ||
		!strings.Contains(adminCard.ActionCard.Text, dev.UDID) ||
		!strings.Contains(adminCard.ActionCard.Text, "iPhone 16 Pro") ||
		len(adminCard.ActionCard.Btns) != 1 || adminCard.ActionCard.Btns[0].Title != "去登记" ||
		!strings.Contains(adminCard.ActionCard.Btns[0].ActionURL, url.QueryEscape("https://ota.example.com/admin/#/devices")) {
		t.Fatalf("unexpected admin device card: %+v", adminCard)
	}

	var prodMsg struct {
		MsgType  string `json:"msgtype"`
		Markdown struct {
			Title, Text string
		} `json:"markdown"`
	}
	must(json.Unmarshal([]byte(prodMsgs[0]), &prodMsg))
	if prodMsg.MsgType != "markdown" || !strings.Contains(prodMsg.Markdown.Title, "iSlate 新设备等待登记") ||
		strings.Contains(prodMsg.Markdown.Text, "/admin") ||
		strings.Contains(prodMsg.Markdown.Text, dev.UDID) ||
		strings.Contains(prodMsg.Markdown.Text, "去登记") ||
		!strings.Contains(prodMsg.Markdown.Text, "管理员正在审核") {
		t.Fatalf("unexpected product pending notice: %+v", prodMsg)
	}

	// Product without its own webhook still notifies the global admin webhook.
	notifyPendingDevice(db, cfg, "var_cine", dev)
	mu.Lock()
	adminCount := len(received["/admin-bot"])
	prodCount := len(received["/prod-bot"])
	mu.Unlock()
	if adminCount != 2 || prodCount != 1 {
		t.Fatalf("expected admin=2 prod=1 for product without webhook, got admin=%d prod=%d", adminCount, prodCount)
	}
}

func TestNotifyDevicesReadyAfterAutoResign(t *testing.T) {
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "aota.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"

	var mu sync.Mutex
	received := map[string][]string{}
	doneCh := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		received[r.URL.Path] = append(received[r.URL.Path], string(body))
		mu.Unlock()
		doneCh <- r.URL.Path
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer srv.Close()

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.Create(&store.Product{ID: "prd_islate", Slug: "islate", Name: "iSlate", Published: true}).Error)
	must(db.Create(&store.Variant{ID: "var_islate", ProductID: "prd_islate", Platform: "ios", Published: true}).Error)
	relSlate := store.Release{ID: "rel_islate", VariantID: "var_islate", Version: "2.4.0", Build: 2408}
	must(db.Create(&relSlate).Error)
	must(db.Create(&store.ProductWebhook{ProductID: "prd_islate", Kind: "dingtalk", URL: srv.URL + "/islate", NotifiedAt: time.Now()}).Error)

	must(db.Create(&store.Product{ID: "prd_iscope", Slug: "iscope", Name: "iScope", Published: true}).Error)
	must(db.Create(&store.Variant{ID: "var_iscope", ProductID: "prd_iscope", Platform: "ios", Published: true}).Error)
	relScope := store.Release{ID: "rel_iscope", VariantID: "var_iscope", Version: "1.2.0", Build: 120}
	must(db.Create(&relScope).Error)
	must(db.Create(&store.ProductWebhook{ProductID: "prd_iscope", Kind: "dingtalk", URL: srv.URL + "/iscope", NotifiedAt: time.Now()}).Error)

	dev := store.IOSDevice{ID: "dev_ready_1", UDID: "00008140-AABBCCDDEEFF0011", DeviceName: "测试机 A", Model: "iPhone17,1", OSVersion: "18.2"}
	must(db.Create(&dev).Error)
	// Device only bound to iSlate, NOT iScope.
	must(db.Create(&store.DeviceAppBinding{ID: "bind_1", DeviceID: dev.ID, UDID: dev.UDID, VariantID: "var_islate"}).Error)

	// Queue auto-resign notifications for both releases, then finish both.
	addResignNotifyDevices(relSlate.ID, []store.IOSDevice{dev})
	addResignNotifyDevices(relScope.ID, []store.IOSDevice{dev})
	recordResign(db, cfg, relSlate, nil)
	recordResign(db, cfg, relScope, nil)

	select {
	case p := <-doneCh:
		if p != "/islate" {
			t.Fatalf("expected /islate ready notice, got %s", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for device.ready webhook")
	}

	// Give any unintended goroutine a brief window, then assert iScope got nothing.
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	slateMsgs := append([]string(nil), received["/islate"]...)
	scopeMsgs := append([]string(nil), received["/iscope"]...)
	mu.Unlock()
	if len(slateMsgs) != 1 || len(scopeMsgs) != 0 {
		t.Fatalf("expected islate=1 iscope=0, got islate=%d iscope=%d", len(slateMsgs), len(scopeMsgs))
	}

	var card struct {
		MsgType    string `json:"msgtype"`
		ActionCard struct {
			Title, Text string
			Btns        []struct{ Title, ActionURL string }
		} `json:"actionCard"`
	}
	must(json.Unmarshal([]byte(slateMsgs[0]), &card))
	if card.MsgType != "actionCard" || !strings.Contains(card.ActionCard.Title, "iSlate 新设备已就绪") ||
		!strings.Contains(card.ActionCard.Text, "2.4.0 (2408)") ||
		!strings.Contains(card.ActionCard.Text, "测试机 A") ||
		len(card.ActionCard.Btns) != 1 || card.ActionCard.Btns[0].Title != "立即安装" ||
		card.ActionCard.Btns[0].ActionURL != "dingtalk://dingtalkclient/page/link?url="+url.QueryEscape("https://ota.example.com/products/islate?r=rel_islate&variant=var_islate")+"&pc_slide=false" {
		t.Fatalf("unexpected device.ready card: %+v", card)
	}

	// Manual resign (no pending devices queued) must not send any product notice.
	recordResign(db, cfg, relSlate, nil)
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	afterManual := len(received["/islate"])
	mu.Unlock()
	if afterManual != 1 {
		t.Fatalf("manual resign unexpectedly triggered ready notice (count=%d)", afterManual)
	}
}

func TestAdminWebhookCRUDAndTest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := store.OpenDB(filepath.Join(t.TempDir(), "aota.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Server.PrimaryDomain = "https://ota.example.com"

	var testBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		testBody = string(b)
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer srv.Close()

	r := gin.New()
	r.GET("/admin/api/admin-webhook", AdminGetAdminWebhook(db))
	r.PUT("/admin/api/admin-webhook", AdminPutAdminWebhook(db))
	r.DELETE("/admin/api/admin-webhook", AdminDeleteAdminWebhook(db))
	r.POST("/admin/api/admin-webhook/test", AdminTestAdminWebhook(db, cfg))

	req := func(method, target, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		hr := httptest.NewRequest(method, target, bytes.NewBufferString(body))
		hr.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, hr)
		return w
	}

	if w := req("GET", "/admin/api/admin-webhook", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"configured":false`) {
		t.Fatalf("initial GET: %d %s", w.Code, w.Body.String())
	}
	putBody := fmt.Sprintf(`{"kind":"dingtalk","url":%q,"secret":"SECtest"}`, srv.URL+"/robot/send?access_token=secret")
	w := req("PUT", "/admin/api/admin-webhook", putBody)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"configured":true`) || !strings.Contains(w.Body.String(), `"secret_set":true`) || strings.Contains(w.Body.String(), "access_token") {
		t.Fatalf("PUT failed or leaked token: %d %s", w.Code, w.Body.String())
	}
	if w := req("POST", "/admin/api/admin-webhook/test", ""); w.Code != 200 || !strings.Contains(testBody, "[测试]") || !strings.Contains(testBody, "去登记") {
		t.Fatalf("POST test failed: %d %s body=%s", w.Code, w.Body.String(), testBody)
	}
	if w := req("DELETE", "/admin/api/admin-webhook", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"configured":false`) {
		t.Fatalf("DELETE failed: %d %s", w.Code, w.Body.String())
	}
}

// Same build on iOS and Android: changelogs differ only in a platform header
// line, so only the shared body is shown, once, and Android links to its install page.
func TestDingTalkCardMergesPlatformChangelogs(t *testing.T) {
	body := "【优化】\n- 新快捷键\n\n【修复】\n- 修复亮度滑块"
	card := dingTalkActionCard(webhookPayload{
		Event:   webhookEventRelease,
		Product: webhookProduct{Name: "iSlate", URL: "https://ota.example.com/products/islate"},
		Releases: []webhookRelease{
			{Platform: "ios", Version: "0.3.1", Build: 69, Changelog: "iSlate 0.3.1 (69)（ios）\n" + body, PageURL: "https://ota.example.com/p?r=ios", DownloadURL: "https://ota.example.com/d/ios"},
			{Platform: "android", Version: "0.3.1", Build: 69, Changelog: "iSlate 0.3.1 (69)（android）\n" + body, PageURL: "https://ota.example.com/p?r=and", DownloadURL: "https://ota.example.com/d/and"},
		},
	})["actionCard"].(gin.H)
	text := card["text"].(string)
	if strings.Count(text, "修复亮度滑块") != 1 || !strings.Contains(text, "**更新内容**\n\n- 【优化】") ||
		strings.Contains(text, "（ios）") || strings.Contains(text, "iOS 更新内容") {
		t.Fatalf("changelog not merged:\n%s", text)
	}
	btns := card["btns"].([]gin.H)
	if !strings.Contains(text, "[安装](https://ota.example.com/p?r=and)") || btns[1]["title"] != "Android 安装" ||
		btns[1]["actionURL"] != dingTalkExternalURL("https://ota.example.com/p?r=and") {
		t.Fatalf("Android should link to its install page: %s %v", text, btns)
	}

	// Overlapping prefix/suffix on a shorter release must not duplicate shared lines.
	overlap := dingTalkActionCard(webhookPayload{
		Event:   webhookEventRelease,
		Product: webhookProduct{Name: "iSlate", URL: "https://ota.example.com/products/islate"},
		Releases: []webhookRelease{
			{Platform: "ios", Version: "0.3.1", Build: 70, Changelog: "通用说明\n补充\n通用说明", PageURL: "https://ota.example.com/p?r=ios"},
			{Platform: "android", Version: "0.3.1", Build: 70, Changelog: "通用说明", PageURL: "https://ota.example.com/p?r=and"},
		},
	})["actionCard"].(gin.H)["text"].(string)
	if strings.Count(overlap, "通用说明") != 1 {
		t.Fatalf("overlapping prefix/suffix duplicated line:\n%s", overlap)
	}
}
