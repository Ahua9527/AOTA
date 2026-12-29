package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Ahua9527/AOTA/internal/apple"
	"github.com/Ahua9527/AOTA/internal/config"
	"github.com/Ahua9527/AOTA/internal/store"
)

// A product's uploads are announced together once no new release has arrived
// for webhookQuietPeriod, so one multi-platform release becomes one message.
const (
	webhookQuietPeriod    = 2 * time.Minute
	webhookPollInterval   = 30 * time.Second
	webhookMaxBackoff     = time.Hour
	webhookChangelogMax   = 1500 // runes of each changelog section shown in a DingTalk card
	webhookDeliverWorkers = 8

	adminDeviceWebhookID = "device_pending"

	webhookEventRelease         = "release.published"
	webhookEventDevice          = "device.pending"
	webhookEventDeviceSubmitted = "device.submitted"
	webhookEventDeviceReady     = "device.ready"
	webhookEventTest            = "test"
)

var webhookHTTP = newWebhookHTTPClient()

func newWebhookHTTPClient() *http.Client {
	tr, ok := http.DefaultTransport.(*http.Transport)
	var transport http.RoundTripper
	if ok {
		cloned := tr.Clone()
		cloned.MaxIdleConnsPerHost = max(cloned.MaxIdleConnsPerHost, webhookDeliverWorkers)
		transport = cloned
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
		// A redirect could send the message somewhere the admin did not configure.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type webhookProduct struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

type webhookRelease struct {
	ID          string    `json:"id"`
	VariantID   string    `json:"variant_id"`
	Platform    string    `json:"platform"`
	Arch        string    `json:"arch,omitempty"`
	Version     string    `json:"version"`
	Build       int64     `json:"build"`
	Channel     string    `json:"channel,omitempty"`
	Changelog   string    `json:"changelog"`
	SizeBytes   int64     `json:"size_bytes"`
	SHA256      string    `json:"sha256"`
	CreatedAt   time.Time `json:"created_at"`
	PageURL     string    `json:"page_url"`
	DownloadURL string    `json:"download_url"`
}

// webhookDevice describes an iOS device in pending/submitted/ready events.
type webhookDevice struct {
	ID        string `json:"id"`
	UDID      string `json:"udid,omitempty"`
	Name      string `json:"name"`
	Model     string `json:"model"`
	OSVersion string `json:"os_version"`
	AdminURL  string `json:"admin_url,omitempty"`
}

// webhookPayload is the body sent to "json" webhooks.
type webhookPayload struct {
	Event    string           `json:"event"`
	Product  webhookProduct   `json:"product"`
	Releases []webhookRelease `json:"releases"`
	Device   *webhookDevice   `json:"device,omitempty"`
	Devices  []webhookDevice  `json:"devices,omitempty"`
}

type webhookEndpoint struct {
	Kind   string
	URL    string
	Secret string
}

func productWebhookEndpoint(h store.ProductWebhook) webhookEndpoint {
	return webhookEndpoint{Kind: h.Kind, URL: h.URL, Secret: h.Secret}
}

func adminWebhookEndpoint(h store.AdminWebhook) webhookEndpoint {
	return webhookEndpoint{Kind: h.Kind, URL: h.URL, Secret: h.Secret}
}

// RunWebhookNotifier announces new releases to product webhooks until the
// process exits. Progress is kept in ProductWebhook.NotifiedAt, so a restart
// neither loses nor repeats an announcement.
func RunWebhookNotifier(db *gorm.DB, cfg *config.Config) {
	n := &webhookNotifier{db: db, cfg: cfg, retry: map[string]webhookRetry{}}
	for range time.Tick(webhookPollInterval) {
		n.deliverPending(context.Background(), time.Now())
	}
}

type webhookRetry struct {
	failures int
	next     time.Time
}

type webhookNotifier struct {
	db      *gorm.DB
	cfg     *config.Config
	mu      sync.Mutex
	writeMu sync.Mutex
	retry   map[string]webhookRetry // in memory: a restart retries at once
}

func (n *webhookNotifier) deliverPending(ctx context.Context, now time.Time) {
	// Single-query idle gate: seek idx_releases_created_at past the earliest
	// webhook cursor and return only webhooks that actually have newer releases.
	var hooks []store.ProductWebhook
	pendingQuery := `
		SELECT DISTINCT pw.product_id, pw.kind, pw.url, pw.secret, pw.notified_at, pw.updated_at
		FROM releases r
		JOIN variants v ON v.id = r.variant_id
		JOIN product_webhooks pw ON pw.product_id = v.product_id
		WHERE r.created_at > (SELECT MIN(COALESCE(notified_at, '')) FROM product_webhooks)
		  AND r.created_at > COALESCE(pw.notified_at, '')
	`
	if store.IsPostgresDB(n.db) {
		pendingQuery = `
		SELECT DISTINCT pw.product_id, pw.kind, pw.url, pw.secret, pw.notified_at, pw.updated_at
		FROM releases r
		JOIN variants v ON v.id = r.variant_id
		JOIN product_webhooks pw ON pw.product_id = v.product_id
		WHERE r.created_at > (SELECT MIN(COALESCE(notified_at, '-infinity'::timestamptz)) FROM product_webhooks)
		  AND r.created_at > COALESCE(pw.notified_at, '-infinity'::timestamptz)
	`
	}
	if err := n.db.Raw(pendingQuery).Scan(&hooks).Error; err != nil {
		log.Printf("[webhook] load webhooks: %v", err)
		return
	}

	n.mu.Lock()
	if n.retry == nil {
		n.retry = map[string]webhookRetry{}
	}
	pendingSet := make(map[string]struct{}, len(hooks))
	due := make([]store.ProductWebhook, 0, len(hooks))
	for _, h := range hooks {
		pendingSet[h.ProductID] = struct{}{}
		if r, ok := n.retry[h.ProductID]; ok && now.Before(r.next) {
			continue
		}
		due = append(due, h)
	}
	for pid, r := range n.retry {
		if _, ok := pendingSet[pid]; !ok && !now.Before(r.next) {
			delete(n.retry, pid)
		}
	}
	n.mu.Unlock()

	if len(due) == 0 {
		return
	}

	domains := publicDomainsForRequest(n.db, n.cfg, nil)
	runOne := func(h store.ProductWebhook) {
		err := n.deliver(ctx, h, now, domains)
		n.mu.Lock()
		if err != nil {
			r := n.retry[h.ProductID]
			r.failures++
			wait := webhookMaxBackoff
			if r.failures <= 6 {
				wait = min(time.Minute<<(r.failures-1), webhookMaxBackoff)
			}
			r.next = now.Add(wait)
			n.retry[h.ProductID] = r
			n.mu.Unlock()
			log.Printf("[webhook] product %s: %v; retrying in %s", h.ProductID, err, wait)
			return
		}
		delete(n.retry, h.ProductID)
		n.mu.Unlock()
	}

	if len(due) == 1 {
		runOne(due[0])
		return
	}

	workers := min(webhookDeliverWorkers, len(due))
	jobs := make(chan store.ProductWebhook, len(due))
	for _, h := range due {
		jobs <- h
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for h := range jobs {
				runOne(h)
			}
		}()
	}
	wg.Wait()
}

// deliver sends one message for h's unannounced releases once the newest is
// older than the quiet period, then moves the cursor past them. Releases on
// unpublished products or variants are skipped, not saved for later.
func (n *webhookNotifier) deliver(ctx context.Context, h store.ProductWebhook, now time.Time, domains publicDomains) error {
	var p store.Product
	if err := n.db.Where("id = ?", h.ProductID).First(&p).Error; err != nil {
		return err
	}
	variants, err := loadWebhookVariants(n.db, p.ID)
	if err != nil || len(variants) == 0 {
		return err
	}
	ids := make([]string, 0, len(variants))
	for id := range variants {
		ids = append(ids, id)
	}
	var rels []store.Release
	chunks := chunkStrings(ids, sqlInChunkSize)
	for _, chunk := range chunks {
		var batch []store.Release
		if err := n.db.Where("variant_id IN ? AND created_at > ?", chunk, h.NotifiedAt).Order("created_at").Find(&batch).Error; err != nil {
			return err
		}
		rels = append(rels, batch...)
	}
	if len(chunks) > 1 {
		slices.SortFunc(rels, func(a, b store.Release) int {
			return a.CreatedAt.Compare(b.CreatedAt)
		})
	}
	if len(rels) == 0 || now.Sub(rels[len(rels)-1].CreatedAt) < webhookQuietPeriod {
		return nil
	}
	cursor := rels[len(rels)-1].CreatedAt
	visible := make([]store.Release, 0, len(rels))
	for _, r := range rels {
		if p.Published && variants[r.VariantID].Published {
			visible = append(visible, r)
		}
	}
	if len(visible) > 0 {
		if err := sendWebhook(ctx, productWebhookEndpoint(h), buildWebhookPayloadWithDomains(domains, webhookEventRelease, p, variants, visible)); err != nil {
			return err
		}
	}
	if !store.IsRemoteDB(n.db) {
		n.writeMu.Lock()
		defer n.writeMu.Unlock()
	}
	return n.db.Model(&store.ProductWebhook{}).Where("product_id = ?", h.ProductID).Update("notified_at", cursor).Error
}

func loadWebhookVariants(db *gorm.DB, productID string) (map[string]store.Variant, error) {
	var vs []store.Variant
	if err := db.Where("product_id = ?", productID).Find(&vs).Error; err != nil {
		return nil, err
	}
	m := make(map[string]store.Variant, len(vs))
	for _, v := range vs {
		m[v.ID] = v
	}
	return m, nil
}

func buildWebhookPayload(db *gorm.DB, cfg *config.Config, event string, p store.Product, variants map[string]store.Variant, rels []store.Release) webhookPayload {
	return buildWebhookPayloadWithDomains(publicDomainsForRequest(db, cfg, nil), event, p, variants, rels)
}

func buildWebhookPayloadWithDomains(d publicDomains, event string, p store.Product, variants map[string]store.Variant, rels []store.Release) webhookPayload {
	key := productPathKey(p)
	out := webhookPayload{
		Event:    event,
		Product:  webhookProduct{ID: p.ID, Slug: p.Slug, Name: p.Name, URL: d.Primary + "/products/" + key},
		Releases: make([]webhookRelease, 0, len(rels)),
	}
	for _, r := range rels {
		v := variants[r.VariantID]
		page := fmt.Sprintf("%s/products/%s?r=%s&variant=%s", d.Primary, key, r.ID, r.VariantID)
		download := d.DownloadBase + "/d/" + r.ID
		if !isPublicProduct(p) { // Direct downloads need a grant; the install page asks for it.
			download = page
		}
		out.Releases = append(out.Releases, webhookRelease{
			ID: r.ID, VariantID: r.VariantID, Platform: v.Platform, Arch: v.Arch, Version: r.Version, Build: r.Build,
			Channel: r.Channel, Changelog: strings.TrimSpace(r.Changelog), SizeBytes: r.SizeBytes, SHA256: r.SHA256, CreatedAt: r.CreatedAt,
			PageURL: page, DownloadURL: download,
		})
	}
	return out
}

var platformNames = map[string]string{"ios": "iOS", "android": "Android", "macos": "macOS", "windows": "Windows", "linux": "Linux"}

// dingTalkActionCard renders the payload as a DingTalk actionCard (or markdown
// notice when no action button should be shown).
func dingTalkActionCard(pl webhookPayload) gin.H {
	switch pl.Event {
	case webhookEventDevice:
		return dingTalkAdminDeviceCard(pl, false)
	case webhookEventDeviceSubmitted:
		return dingTalkProductDeviceSubmittedCard(pl)
	case webhookEventDeviceReady:
		return dingTalkProductDeviceReadyCard(pl)
	case webhookEventTest:
		if pl.Device != nil {
			return dingTalkAdminDeviceCard(pl, true)
		}
	}
	if pl.Device != nil {
		return dingTalkAdminDeviceCard(pl, false)
	}
	title := pl.Product.Name + " 新版本"
	if n := len(pl.Releases); n > 0 {
		title += " " + pl.Releases[n-1].Version
	}
	if pl.Event == webhookEventTest {
		title = "[测试] " + title
	}
	perPlatform := map[string]int{}
	for _, r := range pl.Releases {
		perPlatform[r.Platform]++
	}
	label := func(r webhookRelease) string {
		name := platformNames[r.Platform]
		if name == "" {
			name = r.Platform
		}
		if perPlatform[r.Platform] > 1 && r.Arch != "" {
			name += " " + r.Arch
		}
		return name
	}

	var b strings.Builder
	fmt.Fprintf(&b, "#### %s\n\n", title)
	if len(pl.Releases) == 0 {
		b.WriteString("这是一条测试消息，产品还没有已上架的版本。\n")
	}
	btns := make([]gin.H, 0, len(pl.Releases)+1)
	for _, r := range pl.Releases {
		version := r.Version
		if r.Build > 0 {
			version += fmt.Sprintf(" (%d)", r.Build)
		}
		action, link := "下载", r.DownloadURL
		// Phones go to the install page: an IPA link does nothing on an iPhone,
		// and a bare APK download skips the page's install guidance.
		if r.Platform == "ios" || r.Platform == "android" {
			action, link = "安装", r.PageURL
		}
		// Text links also open where card buttons are blocked.
		fmt.Fprintf(&b, "- **%s** %s · [%s](%s)\n", label(r), version, action, link)
		btns = append(btns, gin.H{"title": label(r) + " " + action, "actionURL": dingTalkExternalURL(link)})
	}
	// One upload per platform usually shares the changelog except for a line
	// or two (such as a "(ios)" header), so only the leading and trailing lines
	// common to all are shown; platform-specific notes are the publisher's job.
	type note struct {
		label string
		lines []string
	}
	var notes []note
	for _, r := range pl.Releases {
		if lines := changelogLines(r.Changelog); len(lines) > 0 {
			notes = append(notes, note{label(r), lines})
		}
	}
	if len(notes) > 0 {
		first := notes[0].lines
		pre, suf, minLen := len(first), len(first), len(first)
		for _, n := range notes[1:] {
			minLen = min(minLen, len(n.lines))
			i := 0
			for i < pre && i < len(n.lines) && n.lines[i] == first[i] {
				i++
			}
			pre = i
			j := 0
			for j < suf && j < len(n.lines) && n.lines[len(n.lines)-1-j] == first[len(first)-1-j] {
				j++
			}
			suf = j
		}
		// Never let the suffix reuse lines already counted in the prefix of any release.
		suf = min(suf, minLen-pre)
		shared := append(append([]string(nil), first[:pre]...), first[len(first)-suf:]...)
		if len(shared) > 0 {
			b.WriteString("\n**更新内容**\n\n" + dingTalkList(shared))
		} else { // Nothing in common: each platform's changelog in full.
			for _, n := range notes {
				b.WriteString("\n**" + n.label + " 更新内容**\n\n" + dingTalkList(n.lines))
			}
		}
	}
	btns = append(btns, gin.H{"title": "打开安装页", "actionURL": dingTalkExternalURL(pl.Product.URL)})
	orientation := "0" // vertical; two buttons fit side by side
	if len(btns) <= 2 {
		orientation = "1"
	}
	return gin.H{"msgtype": "actionCard", "actionCard": gin.H{"title": title, "text": b.String(), "btnOrientation": orientation, "btns": btns}}
}

func formatWebhookDeviceName(d webhookDevice) string {
	model := apple.ModelName(d.Model)
	return strings.Join(strings.Fields(coalesceFirstNonEmpty(d.Name, model, d.ID)), " ")
}

func formatWebhookDeviceModel(d webhookDevice) string {
	return apple.ModelName(d.Model)
}

// dingTalkAdminDeviceCard asks an admin to register a tester's device with Apple.
func dingTalkAdminDeviceCard(pl webhookPayload, isTest bool) gin.H {
	d := pl.Device
	title := pl.Product.Name + " 有新设备待登记"
	if isTest {
		title = "[测试] " + title
	}
	name := formatWebhookDeviceName(*d)
	model := formatWebhookDeviceModel(*d)
	var b strings.Builder
	fmt.Fprintf(&b, "#### %s\n\n- 应用：%s\n- 设备：%s\n", title, pl.Product.Name, name)
	if model != "" && d.OSVersion != "" {
		fmt.Fprintf(&b, "- 型号：%s · iOS %s\n", model, d.OSVersion)
	} else if model != "" {
		fmt.Fprintf(&b, "- 型号：%s\n", model)
	}
	if d.UDID != "" {
		fmt.Fprintf(&b, "- UDID：`%s`\n", d.UDID)
	}
	fmt.Fprintf(&b, "\n请管理员前往后台「iOS 设备」完成 Apple 登记；登记后将自动重签最新版本并通知产品群。[去登记](%s)\n", d.AdminURL)
	return gin.H{"msgtype": "actionCard", "actionCard": gin.H{"title": title, "text": b.String(), "btnOrientation": "1",
		"btns": []gin.H{{"title": "去登记", "actionURL": dingTalkExternalURL(d.AdminURL)}}}}
}

// dingTalkProductDeviceSubmittedCard informs the product group that a new
// device was submitted and is awaiting admin review/registration (no admin CTA).
func dingTalkProductDeviceSubmittedCard(pl webhookPayload) gin.H {
	d := pl.Device
	title := pl.Product.Name + " 新设备等待登记"
	name := formatWebhookDeviceName(*d)
	model := formatWebhookDeviceModel(*d)
	var b strings.Builder
	fmt.Fprintf(&b, "#### %s\n\n- 设备：%s\n", title, name)
	if model != "" && d.OSVersion != "" {
		fmt.Fprintf(&b, "- 型号：%s · iOS %s\n", model, d.OSVersion)
	} else if model != "" {
		fmt.Fprintf(&b, "- 型号：%s\n", model)
	}
	b.WriteString("\n设备信息已提交，管理员正在审核并登记至 Apple 开发者账号。登记并自动重签完成后，将在此群通知安装。\n")
	return gin.H{"msgtype": "markdown", "markdown": gin.H{"title": title, "text": b.String()}}
}

// dingTalkProductDeviceReadyCard informs the product group that newly
// registered device(s) have finished auto-resigning and can now install.
func dingTalkProductDeviceReadyCard(pl webhookPayload) gin.H {
	title := pl.Product.Name + " 新设备已就绪"
	var b strings.Builder
	fmt.Fprintf(&b, "#### %s\n\n", title)
	installURL := pl.Product.URL
	if len(pl.Releases) > 0 {
		r := pl.Releases[0]
		if r.PageURL != "" {
			installURL = r.PageURL
		}
		version := r.Version
		if r.Build > 0 {
			version += fmt.Sprintf(" (%d)", r.Build)
		}
		if version != "" {
			fmt.Fprintf(&b, "- 版本：%s\n", version)
		}
	}
	names := make([]string, 0, len(pl.Devices))
	for _, d := range pl.Devices {
		label := formatWebhookDeviceName(d)
		model := formatWebhookDeviceModel(d)
		if model != "" && model != label {
			label += "（" + model + "）"
		}
		names = append(names, label)
	}
	if len(names) > 0 {
		fmt.Fprintf(&b, "- 已就绪设备：%s\n", strings.Join(names, "、"))
	}
	fmt.Fprintf(&b, "\n最新版本已完成自动重签，请返回安装页点击安装。[立即安装](%s)\n", installURL)
	return gin.H{"msgtype": "actionCard", "actionCard": gin.H{
		"title":          title,
		"text":           b.String(),
		"btnOrientation": "1",
		"btns":           []gin.H{{"title": "立即安装", "actionURL": dingTalkExternalURL(installURL)}},
	}}
}

// notifyPendingDevice dispatches UDID registration notices when a tester binds
// an unregistered device:
//  1. Global admin webhook (if configured): actionable card with "去登记" link.
//  2. Product webhook (if configured): tester-facing notice (no admin button)
//     stating that an admin is reviewing and registering the device.
func notifyPendingDevice(db *gorm.DB, cfg *config.Config, variantID string, dev store.IOSDevice) {
	pctx, err := loadVariantProductContext(db, variantID)
	if err != nil {
		log.Printf("[webhook] pending device: %v", err)
		return
	}
	d := publicDomainsForRequest(db, cfg, nil)
	prod := webhookProduct{
		ID:   pctx.Product.ID,
		Slug: pctx.Product.Slug,
		Name: pctx.Product.Name,
		URL:  d.Primary + "/products/" + productPathKey(pctx.Product),
	}

	var adminHook store.AdminWebhook
	if err := db.Where("id = ?", adminDeviceWebhookID).Limit(1).Find(&adminHook).Error; err != nil {
		log.Printf("[webhook] load admin webhook: %v", err)
	} else if adminHook.ID != "" {
		pl := webhookPayload{
			Event:    webhookEventDevice,
			Product:  prod,
			Releases: []webhookRelease{},
			Device: &webhookDevice{
				ID:        dev.ID,
				UDID:      dev.UDID,
				Name:      dev.DeviceName,
				Model:     dev.Model,
				OSVersion: dev.OSVersion,
				AdminURL:  d.Primary + "/admin/#/devices",
			},
		}
		sendCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := sendWebhook(sendCtx, adminWebhookEndpoint(adminHook), pl); err != nil {
			log.Printf("[webhook] admin pending device (%s): %v", pctx.Product.ID, err)
		}
		cancel()
	}

	var prodHook store.ProductWebhook
	if err := db.Where("product_id = ?", pctx.Product.ID).Limit(1).Find(&prodHook).Error; err != nil {
		log.Printf("[webhook] load product webhook: %v", err)
	} else if prodHook.ProductID != "" {
		pl := webhookPayload{
			Event:    webhookEventDeviceSubmitted,
			Product:  prod,
			Releases: []webhookRelease{},
			Device: &webhookDevice{
				ID:        dev.ID,
				Name:      dev.DeviceName,
				Model:     dev.Model,
				OSVersion: dev.OSVersion,
			},
		}
		sendCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if err := sendWebhook(sendCtx, productWebhookEndpoint(prodHook), pl); err != nil {
			log.Printf("[webhook] product %s device submitted: %v", prodHook.ProductID, err)
		}
		cancel()
	}
}

// notifyDevicesReadyAfterResign announces to the product's webhook that
// auto-resigning has finished for newly registered device(s) bound to rel's
// variant, so testers can now install the latest build.
func notifyDevicesReadyAfterResign(db *gorm.DB, cfg *config.Config, rel store.Release, devices []store.IOSDevice) {
	if len(devices) == 0 {
		return
	}
	udids := make([]string, 0, len(devices))
	byUDID := make(map[string]store.IOSDevice, len(devices))
	for _, d := range devices {
		u := strings.ToLower(strings.TrimSpace(d.UDID))
		if u == "" {
			continue
		}
		udids = append(udids, u)
		byUDID[u] = d
	}
	if len(udids) == 0 {
		return
	}
	var bindings []store.DeviceAppBinding
	if err := db.Where("variant_id = ? AND LOWER(ud_id) IN ?", rel.VariantID, udids).Find(&bindings).Error; err != nil {
		log.Printf("[webhook] device ready bindings: %v", err)
		return
	}
	matched := make([]webhookDevice, 0, len(bindings))
	seen := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		u := strings.ToLower(strings.TrimSpace(b.UDID))
		dev, ok := byUDID[u]
		if !ok || seen[dev.ID] {
			continue
		}
		seen[dev.ID] = true
		matched = append(matched, webhookDevice{
			ID:        dev.ID,
			Name:      dev.DeviceName,
			Model:     dev.Model,
			OSVersion: dev.OSVersion,
		})
	}
	if len(matched) == 0 {
		return
	}
	pctx, err := loadVariantProductContext(db, rel.VariantID)
	if err != nil {
		log.Printf("[webhook] device ready product: %v", err)
		return
	}
	if !pctx.Product.Published || !pctx.Variant.Published {
		return
	}
	var h store.ProductWebhook
	if err := db.Where("product_id = ?", pctx.Product.ID).Limit(1).Find(&h).Error; err != nil || h.ProductID == "" {
		if err != nil {
			log.Printf("[webhook] device ready load hook: %v", err)
		}
		return
	}
	var fresh store.Release
	if err := db.Where("id = ?", rel.ID).First(&fresh).Error; err == nil {
		rel = fresh
	}
	pl := buildWebhookPayload(db, cfg, webhookEventDeviceReady, pctx.Product, map[string]store.Variant{pctx.Variant.ID: pctx.Variant}, []store.Release{rel})
	pl.Devices = matched
	sendCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := sendWebhook(sendCtx, productWebhookEndpoint(h), pl); err != nil {
		log.Printf("[webhook] product %s device ready: %v", h.ProductID, err)
	}
}

// dingTalkExternalURL wraps a link so DingTalk opens it in the system browser
// on desktop. DingTalk blocks card buttons that point straight at domains it
// has not approved.
func dingTalkExternalURL(link string) string {
	return "dingtalk://dingtalkclient/page/link?url=" + url.QueryEscape(link) + "&pc_slide=false"
}

// changelogLines splits a changelog into its non-empty lines without list markers.
func changelogLines(changelog string) []string {
	var out []string
	for _, line := range strings.Split(changelog, "\n") {
		if line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*•")); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// dingTalkList renders lines as a markdown list, cut to webhookChangelogMax runes.
func dingTalkList(lines []string) string {
	var b strings.Builder
	left := webhookChangelogMax
	for _, line := range lines {
		if left == 0 {
			b.WriteString("…\n")
			break
		}
		r := []rune(line)
		if len(r) > left {
			b.WriteString("- " + string(r[:left]) + "…\n")
			break
		}
		left -= len(r)
		b.WriteString("- " + line + "\n")
	}
	return b.String()
}

// dingTalkSignedURL adds DingTalk's "加签" parameters: the base64 HMAC-SHA256
// of "<timestamp ms>\n<secret>" keyed by the secret.
func dingTalkSignedURL(raw, secret string, now time.Time) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("invalid webhook URL")
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\n" + secret))
	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// sendWebhook posts the payload. Errors never include the URL, which holds
// the bot's access token.
func sendWebhook(ctx context.Context, h webhookEndpoint, pl webhookPayload) error {
	target, body := h.URL, []byte(nil)
	var err error
	if h.Kind == "dingtalk" {
		body, err = json.Marshal(dingTalkActionCard(pl))
		if err == nil && h.Secret != "" {
			target, err = dingTalkSignedURL(h.URL, h.Secret, time.Now())
		}
	} else {
		body, err = json.Marshal(pl)
	}
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "AOTA-Webhook")
	if h.Kind == "json" {
		req.Header.Set("X-AOTA-Event", pl.Event)
		if h.Secret != "" {
			mac := hmac.New(sha256.New, []byte(h.Secret))
			mac.Write(body)
			req.Header.Set("X-AOTA-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		}
	}
	resp, err := webhookHTTP.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("endpoint returned HTTP %d", resp.StatusCode)
	}
	if h.Kind == "dingtalk" {
		// DingTalk answers HTTP 200 even when it rejects the message.
		var r struct {
			ErrCode int    `json:"errcode"`
			ErrMsg  string `json:"errmsg"`
		}
		if json.Unmarshal(data, &r) != nil {
			return errors.New("DingTalk returned an unreadable response")
		}
		if r.ErrCode != 0 {
			return fmt.Errorf("DingTalk error %d: %s", r.ErrCode, r.ErrMsg)
		}
	}
	return nil
}

type productWebhookView struct {
	Configured bool   `json:"configured"`
	Kind       string `json:"kind,omitempty"`
	Host       string `json:"host,omitempty"` // only the host: path and query may hold tokens
	SecretSet  bool   `json:"secret_set"`
}

func webhookView(h webhookEndpoint) productWebhookView {
	host := ""
	if u, err := url.Parse(h.URL); err == nil {
		host = u.Host
	}
	return productWebhookView{Configured: true, Kind: h.Kind, Host: host, SecretSet: h.Secret != ""}
}

func validateWebhookInput(kind, rawURL string, requiredURL bool) (string, string) {
	if kind != "dingtalk" && kind != "json" {
		return "INVALID_REQUEST", "kind must be dingtalk or json"
	}
	if requiredURL && rawURL == "" {
		return "INVALID_REQUEST", "webhook url is required"
	}
	if rawURL != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return "INVALID_REQUEST", "webhook url must be an http or https address"
		}
	}
	return "", ""
}

type webhookError struct {
	Status  int
	Code    string
	Message string
}

func (e *webhookError) Error() string { return e.Message }

func writeWebhookError(c *gin.Context, err error) {
	var we *webhookError
	if errors.As(err, &we) {
		errJSON(c, we.Status, we.Code, we.Message)
		return
	}
	errJSON(c, http.StatusInternalServerError, "DB", err.Error())
}

func getAdminWebhook(db *gorm.DB) (productWebhookView, error) {
	var h store.AdminWebhook
	if err := db.Where("id = ?", adminDeviceWebhookID).First(&h).Error; err != nil {
		if isMissingRecord(err) {
			return productWebhookView{}, nil
		}
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	return webhookView(adminWebhookEndpoint(h)), nil
}

func putAdminWebhook(db *gorm.DB, kind, rawURL, secret string) (productWebhookView, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	rawURL, secret = strings.TrimSpace(rawURL), strings.TrimSpace(secret)
	var h store.AdminWebhook
	err := db.Where("id = ?", adminDeviceWebhookID).First(&h).Error
	if err != nil && !isMissingRecord(err) {
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	isNew := err != nil
	if code, msg := validateWebhookInput(kind, rawURL, isNew); code != "" {
		return productWebhookView{}, &webhookError{Status: http.StatusBadRequest, Code: code, Message: msg}
	}
	if isNew {
		h = store.AdminWebhook{ID: adminDeviceWebhookID}
	}
	if rawURL != "" {
		h.URL = rawURL
	}
	if secret != "" {
		h.Secret = secret
	}
	h.Kind, h.UpdatedAt = kind, time.Now()
	if err := db.Save(&h).Error; err != nil {
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	return webhookView(adminWebhookEndpoint(h)), nil
}

func deleteAdminWebhook(db *gorm.DB) (productWebhookView, error) {
	if err := db.Where("id = ?", adminDeviceWebhookID).Delete(&store.AdminWebhook{}).Error; err != nil {
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	return productWebhookView{}, nil
}

func testAdminWebhook(ctx context.Context, db *gorm.DB, cfg *config.Config) error {
	var h store.AdminWebhook
	if err := db.Where("id = ?", adminDeviceWebhookID).First(&h).Error; err != nil {
		if isMissingRecord(err) {
			return &webhookError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "admin webhook not configured"}
		}
		return &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	d := publicDomainsForRequest(db, cfg, nil)
	s, _ := getCachedSettings(db)
	name := coalesceFirstNonEmpty(strings.TrimSpace(s.Organization), "AOTA")
	pl := webhookPayload{
		Event:    webhookEventTest,
		Product:  webhookProduct{ID: "test", Slug: "test", Name: name, URL: d.Primary + "/admin/#/devices"},
		Releases: []webhookRelease{},
		Device: &webhookDevice{
			ID:        "dev_test",
			UDID:      "00008140-000000000000TEST",
			Name:      "测试设备",
			Model:     "iPhone17,1",
			OSVersion: "18.2",
			AdminURL:  d.Primary + "/admin/#/devices",
		},
	}
	if err := sendWebhook(ctx, adminWebhookEndpoint(h), pl); err != nil {
		return &webhookError{Status: http.StatusBadGateway, Code: "WEBHOOK_FAILED", Message: err.Error()}
	}
	return nil
}

func getProductWebhook(db *gorm.DB, productID string) (productWebhookView, error) {
	var h store.ProductWebhook
	if err := db.Where("product_id = ?", productID).First(&h).Error; err != nil {
		if isMissingRecord(err) {
			return productWebhookView{}, nil
		}
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	return webhookView(productWebhookEndpoint(h)), nil
}

func putProductWebhook(db *gorm.DB, productID, kind, rawURL, secret string) (productWebhookView, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	rawURL, secret = strings.TrimSpace(rawURL), strings.TrimSpace(secret)
	var h store.ProductWebhook
	err := db.Where("product_id = ?", productID).First(&h).Error
	if err != nil && !isMissingRecord(err) {
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	isNew := err != nil
	if code, msg := validateWebhookInput(kind, rawURL, isNew); code != "" {
		return productWebhookView{}, &webhookError{Status: http.StatusBadRequest, Code: code, Message: msg}
	}
	if isNew {
		h = store.ProductWebhook{ProductID: productID, NotifiedAt: time.Now()}
	}
	if rawURL != "" {
		h.URL = rawURL
	}
	if secret != "" {
		h.Secret = secret
	}
	h.Kind, h.UpdatedAt = kind, time.Now()
	if err := db.Save(&h).Error; err != nil {
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	return webhookView(productWebhookEndpoint(h)), nil
}

func deleteProductWebhook(db *gorm.DB, productID string) (productWebhookView, error) {
	if err := db.Where("product_id = ?", productID).Delete(&store.ProductWebhook{}).Error; err != nil {
		return productWebhookView{}, &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	return productWebhookView{}, nil
}

func testProductWebhook(ctx context.Context, db *gorm.DB, cfg *config.Config, p store.Product) error {
	var h store.ProductWebhook
	if err := db.Where("product_id = ?", p.ID).First(&h).Error; err != nil {
		if isMissingRecord(err) {
			return &webhookError{Status: http.StatusNotFound, Code: "NOT_FOUND", Message: "webhook not configured"}
		}
		return &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	var published []store.Variant
	if err := db.Where("product_id = ? AND published = ?", p.ID, true).Order("sort_order, created_at").Find(&published).Error; err != nil {
		return &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
	}
	variants := make(map[string]store.Variant, len(published))
	var rels []store.Release
	for _, v := range published {
		variants[v.ID] = v
		var r store.Release
		if err := db.Where("variant_id = ?", v.ID).Order("created_at desc").First(&r).Error; err == nil {
			rels = append(rels, r)
		} else if !isMissingRecord(err) {
			return &webhookError{Status: http.StatusInternalServerError, Code: "DB", Message: err.Error()}
		}
	}
	if err := sendWebhook(ctx, productWebhookEndpoint(h), buildWebhookPayload(db, cfg, webhookEventTest, p, variants, rels)); err != nil {
		return &webhookError{Status: http.StatusBadGateway, Code: "WEBHOOK_FAILED", Message: err.Error()}
	}
	return nil
}

func AdminGetAdminWebhook(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		view, err := getAdminWebhook(db)
		if err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, view)
	}
}

func AdminPutAdminWebhook(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in struct {
			Kind   string `json:"kind"`
			URL    string `json:"url"`
			Secret string `json:"secret"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			errJSON(c, http.StatusBadRequest, "INVALID_REQUEST", "invalid webhook payload")
			return
		}
		view, err := putAdminWebhook(db, in.Kind, in.URL, in.Secret)
		if err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, view)
	}
}

func AdminDeleteAdminWebhook(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		view, err := deleteAdminWebhook(db)
		if err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, view)
	}
}

func AdminTestAdminWebhook(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := testAdminWebhook(c.Request.Context(), db, cfg); err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, gin.H{"sent": true})
	}
}

func AdminGetProductWebhook(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		view, err := getProductWebhook(db, p.ID)
		if err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, view)
	}
}

// AdminPutProductWebhook creates or updates the product's webhook. An empty
// url or secret keeps the stored value. A new webhook starts announcing from
// now, not from the product's past releases.
func AdminPutProductWebhook(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		var in struct {
			Kind   string `json:"kind"`
			URL    string `json:"url"`
			Secret string `json:"secret"`
		}
		if err := c.ShouldBindJSON(&in); err != nil {
			errJSON(c, http.StatusBadRequest, "INVALID_REQUEST", "invalid webhook payload")
			return
		}
		view, err := putProductWebhook(db, p.ID, in.Kind, in.URL, in.Secret)
		if err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, view)
	}
}

func AdminDeleteProductWebhook(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		view, err := deleteProductWebhook(db, p.ID)
		if err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, view)
	}
}

// AdminTestProductWebhook sends the newest release of each published variant
// as a test message. It does not move the announcement cursor.
func AdminTestProductWebhook(db *gorm.DB, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		p, err := findAdminProduct(db, c.Param("productID"))
		if err != nil {
			errJSON(c, http.StatusNotFound, "NOT_FOUND", "product not found")
			return
		}
		if err := testProductWebhook(c.Request.Context(), db, cfg, p); err != nil {
			writeWebhookError(c, err)
			return
		}
		okJSON(c, http.StatusOK, gin.H{"sent": true})
	}
}
