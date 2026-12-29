package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/issuereport"
)

type ReleaseManifest struct {
	Product            string             `json:"product"`
	ProductName        string             `json:"product_name,omitempty"`
	Description        string             `json:"description,omitempty"`
	Version            string             `json:"version,omitempty"`
	Build              int64              `json:"build,omitempty"`
	Channel            string             `json:"channel,omitempty"`
	MinOS              string             `json:"min_os,omitempty"`
	Changelog          string             `json:"changelog,omitempty"`
	ChangelogFile      string             `json:"changelog_file,omitempty"`
	SparkleEdSignature string             `json:"sparkle_ed_signature,omitempty"`
	CreateMissing      bool               `json:"create_missing,omitempty"`
	Public             bool               `json:"public,omitempty"`
	Artifacts          []ManifestArtifact `json:"artifacts"`
}

type ManifestArtifact struct {
	File               string `json:"file"`
	Platform           string `json:"platform,omitempty"`
	Arch               string `json:"arch,omitempty"`
	InstallerType      string `json:"installer_type,omitempty"`
	VariantID          string `json:"variant_id,omitempty"`
	DisplayName        string `json:"display_name,omitempty"`
	Identifier         string `json:"identifier,omitempty"`
	MinOS              string `json:"min_os,omitempty"`
	Version            string `json:"version,omitempty"`
	Build              int64  `json:"build,omitempty"`
	Channel            string `json:"channel,omitempty"`
	Changelog          string `json:"changelog,omitempty"`
	SparkleEdSignature string `json:"sparkle_ed_signature,omitempty"`
}

type releaseMetaFlags struct {
	product, version, channel, minOS, changelog, changelogFile, sparkleEdSignature string
	// idempotencyKey replaces the request key the CLI makes for each upload.
	idempotencyKey                                         optionalStringFlag
	build                                                  int64
	createMissing, noSmart, dryRun, noLANCache, updateIcon bool
}

func bindReleaseMetaFlags(fs *flag.FlagSet, m *releaseMetaFlags) {
	fs.StringVar(&m.product, "product", "", "")
	fs.StringVar(&m.version, "version", "", "")
	fs.Int64Var(&m.build, "build", 0, "")
	fs.StringVar(&m.channel, "channel", "", "")
	fs.StringVar(&m.minOS, "min-os", "", "")
	fs.StringVar(&m.changelog, "changelog", "", "")
	fs.StringVar(&m.changelogFile, "changelog-file", "", "")
	fs.StringVar(&m.sparkleEdSignature, "sparkle-ed-signature", "", "")
	fs.BoolVar(&m.createMissing, "create-missing", false, "")
	fs.BoolVar(&m.noSmart, "no-smart", false, "")
	fs.BoolVar(&m.dryRun, "dry-run", false, "")
	fs.BoolVar(&m.noLANCache, "no-lan-cache", false, "")
	fs.BoolVar(&m.updateIcon, "update-icon", false, "")
	fs.Var(&m.idempotencyKey, "idempotency-key", "")
}

var resignPollIntervals = []time.Duration{
	300 * time.Millisecond,
	600 * time.Millisecond,
	1500 * time.Millisecond,
	3 * time.Second,
}

func (a *App) runRelease(ctx context.Context, args []string) error {
	del := func(r []string) error {
		return a.confirmDelete(r, "release", "aota release delete <release-id> --yes", func(c *client.Client, id string) error { return c.DeleteRelease(ctx, id) })
	}
	list := func(r []string) error { return a.runReleaseList(ctx, r) }
	pub := func(r []string) error { return a.runReleasePublish(ctx, r) }
	return a.dispatch(args, "release", "aota release <list|parse|upload|publish|update|resign|delete> [flags]", map[string]func([]string) error{
		"list": list, "ls": list, "parse": func(r []string) error { return a.runReleaseParse(ctx, r) },
		"upload": func(r []string) error { return a.runReleaseUpload(ctx, r) }, "publish": pub, "deploy": pub, "delete": del, "rm": del,
		"update": func(r []string) error { return a.runReleaseUpdate(ctx, r) },
		"resign": func(r []string) error { return a.runReleaseResign(ctx, r) },
	})
}

func (a *App) runReleaseResign(ctx context.Context, args []string) error {
	const usage = "aota release resign [<release-id>] [--variant <variant-id>] [--product <id|slug>] [--no-lan-cache] [--wait] [--timeout <duration>] [--json]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("release resign", flag.ContinueOnError)
	variantID := fs.String("variant", "", "")
	productRef := fs.String("product", "", "")
	noLANCache := fs.Bool("no-lan-cache", false, "")
	wait := fs.Bool("wait", false, "")
	timeoutRaw := fs.String("timeout", "2m", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	releaseID := ""
	if len(pos) == 1 {
		releaseID = strings.TrimSpace(pos[0])
	}
	vID, pRef := strings.TrimSpace(*variantID), strings.TrimSpace(*productRef)
	if releaseID == "" && vID == "" && pRef == "" {
		return &UsageError{Code: "INVALID_ARGS", Message: "specify <release-id>, --variant <id>, or --product <id|slug>"}
	}
	timeout, err := time.ParseDuration(strings.TrimSpace(*timeoutRaw))
	if err != nil || timeout <= 0 {
		return &UsageError{Code: "INVALID_FLAGS", Message: "invalid --timeout duration (example: 2m, 90s)"}
	}
	a.beginIssueWatch(issuereport.OperationResign)
	a.noteIssueContext("release_id", releaseID)
	a.noteIssueContext("variant_id", vID)
	a.noteIssueContext("product", pRef)
	c, conf, err := a.newClient(true)
	if err != nil {
		return err
	}
	var resolvedProduct *client.ProductSummary
	if releaseID == "" {
		if vID != "" {
			stats, err := c.GetVariantStats(ctx, vID)
			if err != nil {
				return err
			}
			if stats.Variant.Platform != "ios" {
				return &UsageError{Code: "INVALID_PLATFORM", Message: fmt.Sprintf("variant %s is %s; only iOS variants can be re-signed", vID, stats.Variant.Platform)}
			}
			if len(stats.Releases) == 0 {
				return &client.APIError{StatusCode: 404, Code: "NOT_FOUND", Message: fmt.Sprintf("variant %s has no releases", vID)}
			}
			p := stats.Product
			resolvedProduct = &p
			releaseID = stats.Releases[0].ID
		} else {
			detail, err := c.GetProduct(ctx, pRef)
			if err != nil {
				return err
			}
			var iosWithRel []client.Variant
			for _, v := range detail.Variants {
				if v.Platform == "ios" && len(v.Releases) > 0 {
					iosWithRel = append(iosWithRel, v)
				}
			}
			if len(iosWithRel) == 0 {
				return &client.APIError{StatusCode: 404, Code: "NOT_FOUND", Message: fmt.Sprintf("product %q has no iOS release to re-sign", pRef)}
			}
			if len(iosWithRel) > 1 {
				return &UsageError{Code: "AMBIGUOUS_VARIANT", Message: fmt.Sprintf("product %q has multiple iOS variants; specify --variant <id> or <release-id>", pRef)}
			}
			p := detail.Product
			resolvedProduct = &p
			releaseID = iosWithRel[0].Releases[0].ID
		}
	}
	res, err := c.ResignRelease(ctx, releaseID, *noLANCache)
	if err != nil {
		return err
	}
	if resolvedProduct != nil {
		if res.PageURL == "" {
			res.PageURL = productPageURL(conf.Server, *resolvedProduct)
		}
		if res.ReleaseURL == "" {
			res.ReleaseURL = releasePageURL(conf.Server, *resolvedProduct, res.ReleaseID)
		}
	}
	if res.PageURL == "" && res.ReleaseURL != "" {
		res.PageURL = pageURLFromReleaseURL(res.ReleaseURL)
	}
	if !*wait {
		if res.PageURL != "" || res.ReleaseURL != "" {
			return a.emit(res, "Queued re-signing for release %s (v%s build %d) via %s\nPage URL:    %s\nRelease URL: %s\n",
				res.ReleaseID, res.Version, res.Build, res.Via, valueOrDash(res.PageURL), valueOrDash(res.ReleaseURL))
		}
		return a.emit(res, "Queued re-signing for release %s (v%s build %d) via %s\n", res.ReleaseID, res.Version, res.Build, res.Via)
	}
	deadline := time.Now().Add(timeout)
	attempt := 0
	for {
		detail, pollErr := c.GetProduct(ctx, res.ProductID)
		if pollErr == nil {
			for _, v := range detail.Variants {
				if v.ID != res.VariantID {
					continue
				}
				for _, rel := range v.Releases {
					if rel.ID == res.ReleaseID && rel.SHA256 != "" && rel.SHA256 != res.SHA256 {
						deviceCount := 0
						if rel.ProvisioningProfile != nil {
							deviceCount = rel.ProvisioningProfile.DeviceCount
						}
						shortSHA := rel.SHA256
						if len(shortSHA) > 12 {
							shortSHA = shortSHA[:12]
						}
						pageURL := firstNonEmpty(res.PageURL, productPageURL(conf.Server, detail.Product))
						releaseURL := firstNonEmpty(res.ReleaseURL, releasePageURL(conf.Server, detail.Product, res.ReleaseID))
						out := map[string]any{
							"release_id":   res.ReleaseID,
							"variant_id":   res.VariantID,
							"product_id":   res.ProductID,
							"version":      res.Version,
							"build":        res.Build,
							"status":       "resigned",
							"via":          res.Via,
							"old_sha256":   res.SHA256,
							"sha256":       rel.SHA256,
							"device_count": deviceCount,
							"lan_only":     rel.LANOnly,
							"page_url":     pageURL,
							"release_url":  releaseURL,
						}
						return a.emit(out, "Re-signed release %s (v%s build %d) via %s (devices=%d, sha256=%s)\nPage URL:    %s\nRelease URL: %s\n",
							res.ReleaseID, res.Version, res.Build, res.Via, deviceCount, shortSHA, valueOrDash(pageURL), valueOrDash(releaseURL))
					}
				}
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return &client.APIError{StatusCode: 504, Code: "RESIGN_TIMEOUT", Message: fmt.Sprintf("timed out waiting for release %s to finish re-signing (queued via %s; check `aota event list`)", res.ReleaseID, res.Via)}
		}
		wait := resignPollIntervals[min(attempt, len(resignPollIntervals)-1)]
		attempt++
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (a *App) runReleaseUpdate(ctx context.Context, args []string) error {
	const usage = "aota release update <release-id> [--changelog <text> | --changelog-file <path>] [--channel <name>] [--min-os <version>] [--sparkle-ed-signature <base64>]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage+"\nOmitted fields are unchanged; an empty value (e.g. --channel \"\") clears the field.")
		return nil
	}
	fs := flag.NewFlagSet("release update", flag.ContinueOnError)
	var changelog, changelogFile, channel, minOS, sparkleEdSignature optionalStringFlag
	fs.Var(&changelog, "changelog", "")
	fs.Var(&changelogFile, "changelog-file", "")
	fs.Var(&channel, "channel", "")
	fs.Var(&minOS, "min-os", "")
	fs.Var(&sparkleEdSignature, "sparkle-ed-signature", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	if changelog.set && changelogFile.set {
		return &UsageError{Code: "INVALID_ARGS", Message: "use either --changelog or --changelog-file, not both"}
	}
	if !changelog.set && !changelogFile.set && !channel.set && !minOS.set && !sparkleEdSignature.set {
		return &UsageError{Code: "NO_UPDATES", Message: "specify at least one of --changelog, --changelog-file, --channel, --min-os, --sparkle-ed-signature"}
	}
	var in client.ReleaseUpdateInput
	if changelog.set {
		in.Changelog = &changelog.value
	}
	if changelogFile.set {
		notes, err := loadChangelog("", changelogFile.value)
		if err != nil {
			return err
		}
		in.Changelog = &notes
	}
	if channel.set {
		in.Channel = &channel.value
	}
	if minOS.set {
		in.MinOS = &minOS.value
	}
	if sparkleEdSignature.set {
		in.SparkleEdSignature = &sparkleEdSignature.value
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	rel, err := c.UpdateRelease(ctx, pos[0], in)
	if err != nil {
		return err
	}
	pageURL := pageURLFromReleaseURL(rel.ReleaseURL)
	out := map[string]any{"release": rel}
	if pageURL != "" {
		out["page_url"] = pageURL
	}
	if rel.ReleaseURL != "" {
		out["release_url"] = rel.ReleaseURL
		return a.emit(out, "Updated release %s (%s build %d)\nPage URL:    %s\nRelease URL: %s\n", rel.ID, valueOrDash(rel.Version), rel.Build, pageURL, rel.ReleaseURL)
	}
	return a.emit(out, "Updated release %s (%s build %d)\n", rel.ID, valueOrDash(rel.Version), rel.Build)
}

func (a *App) runReleaseList(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota release list <product-id-or-slug> [--platform <p>] [--variant <id>]")
		return nil
	}
	fs := flag.NewFlagSet("release list", flag.ContinueOnError)
	platFilter, varFilter := fs.String("platform", "", ""), fs.String("variant", "", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: aota release list <product-id-or-slug>"}
	}
	normPlat := ""
	if *platFilter != "" {
		if normPlat = NormalizePlatform(*platFilter); normPlat == "" {
			return &UsageError{Code: "INVALID_PLATFORM", Message: "unsupported platform " + *platFilter}
		}
	}
	c, res, err := a.newClient(true)
	if err != nil {
		return err
	}
	detail, err := c.GetProduct(ctx, pos[0])
	if err != nil {
		return err
	}
	detail.Product.AccessMode = normalizeAccessMode(detail.Product.AccessMode)
	sparkleFeed := resolveSparkleFeed(detail.Product, detail.Variants, detail.SparkleFeed, res.Server)
	pageURL := productPageURL(res.Server, detail.Product)
	detail.Product.PageURL = pageURL
	var items []map[string]any
	var rows [][]any
	for _, v := range detail.Variants {
		if (normPlat != "" && NormalizePlatform(v.Platform) != normPlat) || (*varFilter != "" && v.ID != *varFilter) {
			continue
		}
		for _, r := range v.Releases {
			relURL := releasePageURL(res.Server, detail.Product, r.ID)
			it := map[string]any{
				"id": r.ID, "variant_id": v.ID, "platform": v.Platform, "arch": v.Arch, "installer_type": v.InstallerType,
				"version": r.Version, "build": r.Build, "channel": r.Channel, "min_os": r.MinOS, "size_bytes": r.SizeBytes,
				"download_count": r.DownloadCount, "file_name": r.FileName, "created_at": r.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
				"lan_only": r.LANOnly, "release_url": relURL,
			}
			if r.SparkleEdSignature != "" {
				it["sparkle_ed_signature"] = r.SparkleEdSignature
			}
			if r.ProvisioningProfile != nil {
				it["provisioning_profile"] = r.ProvisioningProfile
			}
			items = append(items, it)
			status := "public"
			if r.LANOnly {
				status = "uploading (office only)"
			}
			rows = append(rows, []any{r.ID, v.Platform, valueOrDash(v.Arch), valueOrDash(r.Version), r.Build, r.DownloadCount, status, valueOrDash(r.FileName), valueOrDash(relURL)})
		}
	}
	if !a.Global.JSON && pageURL != "" {
		fmt.Fprintf(a.Stdout, "Page URL: %s\n", pageURL)
	}
	return a.emitTable(map[string]any{"product": detail.Product, "page_url": pageURL, "sparkle_feed": sparkleFeed, "items": items, "total": len(items)},
		"No releases found.", "RELEASE ID\tPLATFORM\tARCH\tVERSION\tBUILD\tDOWNLOADS\tSTATUS\tFILE\tRELEASE URL", rows, "%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s")
}

func (a *App) runReleaseParse(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota release parse <file> [--remote] [--local]")
		return nil
	}
	fs := flag.NewFlagSet("release parse", flag.ContinueOnError)
	localOnly := fs.Bool("local", false, "")
	remote := fs.Bool("remote", false, "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: aota release parse <file> [--remote] [--local]"}
	}
	if *localOnly && *remote {
		return &UsageError{Code: "INVALID_FLAGS", Message: "cannot use --local and --remote together"}
	}
	st, err := os.Stat(pos[0])
	if err != nil {
		return &UsageError{Code: "FILE_NOT_FOUND", Message: err.Error()}
	}
	detected := DetectArtifact(pos[0])
	out := map[string]any{"file": pos[0], "size_bytes": st.Size(), "detected": detected}
	ext := DetectFileExt(pos[0])
	if *remote {
		a.beginIssueWatch(issuereport.OperationUpload)
		a.noteIssueContext("file_ext", ext)
		a.noteIssueContext("stage", "parse")
		c, _, err := a.newClient(true)
		if err != nil {
			return err
		}
		parsed, err := c.ParseApp(ctx, pos[0])
		if err != nil {
			return err
		}
		if _, ok := parsed["icon_base64"]; ok {
			parsed["has_icon"] = true
			delete(parsed, "icon_base64")
		}
		out["parsed"] = parsed
	} else if ext == ".ipa" || ext == ".apk" {
		parsed, err := parseAppLocal(pos[0], st.Size())
		if err != nil {
			return &UsageError{Code: "PARSE_ERROR", Message: err.Error()}
		}
		out["parsed"] = parsed
	}
	if a.Global.JSON {
		a.writeJSON(out)
		return nil
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "File:\t%s (%d bytes)\nPlatform:\t%s\nArch:\t%s\nInstaller:\t%s\nVersion Hint:\t%s\n",
		detected.FileName, st.Size(), valueOrDash(detected.Platform), valueOrDash(detected.Arch), valueOrDash(detected.InstallerType), valueOrDash(detected.Version))
	if parsed, ok := out["parsed"].(map[string]any); ok {
		for _, k := range []string{"app_name", "bundle_id", "package_name", "version", "version_name", "build", "version_code", "min_os", "min_sdk"} {
			if v, exists := parsed[k]; exists && fmt.Sprint(v) != "" {
				fmt.Fprintf(tw, "Parsed %s:\t%v\n", k, v)
			}
		}
	}
	_ = tw.Flush()
	return nil
}

func useSmartUpload(noSmart bool, spec ArtifactSpec) bool {
	ext := DetectFileExt(spec.FilePath)
	return !noSmart && (spec.Platform == "ios" || spec.Platform == "android" || ext == ".ipa" || ext == ".apk")
}

func applySpecOverrides(s *ArtifactSpec, platform, arch, inst, source string) error {
	if platform != "" {
		if s.Platform = NormalizePlatform(platform); s.Platform == "" {
			return &UsageError{Code: "INVALID_PLATFORM", Message: "unsupported platform " + platform}
		}
		if source != "" {
			s.DetectedBy = source
		}
	}
	if arch != "" {
		s.Arch = NormalizeArch(arch)
	}
	if inst != "" {
		s.InstallerType = strings.ToLower(strings.TrimSpace(inst))
	}
	return nil
}

func (a *App) runReleaseUpload(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota release upload <file> (--variant <id> | --product <id|slug>) [flags]")
		return nil
	}
	fs := flag.NewFlagSet("release upload", flag.ContinueOnError)
	variantID, platform, arch, inst := fs.String("variant", "", ""), fs.String("platform", "", ""), fs.String("arch", "", ""), fs.String("installer-type", "", "")
	var meta releaseMetaFlags
	bindReleaseMetaFlags(fs, &meta)
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: aota release upload <file> (--variant <id> | --product <id|slug>) [flags]"}
	}
	if err := validRequestKey(meta.idempotencyKey, 128); err != nil {
		return err
	}
	if _, err := os.Stat(pos[0]); err != nil {
		return &UsageError{Code: "FILE_NOT_FOUND", Message: err.Error()}
	}
	notes, err := loadChangelog(meta.changelog, meta.changelogFile)
	if err != nil {
		return err
	}
	spec := DetectArtifact(pos[0])
	if err := applySpecOverrides(&spec, *platform, *arch, *inst, ""); err != nil {
		return err
	}
	applySharedReleaseDefaults(&spec, meta.version, meta.build, meta.channel, meta.minOS, notes, meta.sparkleEdSignature)

	targetVID, prodRef := strings.TrimSpace(*variantID), strings.TrimSpace(meta.product)
	if targetVID == "" && prodRef == "" {
		return &UsageError{Code: "MISSING_TARGET", Message: "specify either --variant <variant-id> or --product <id|slug>"}
	}
	a.beginIssueWatch(issuereport.OperationUpload)
	a.noteIssueContext("product", prodRef)
	a.noteIssueContext("variant_id", targetVID)
	a.noteIssueContext("platform", spec.Platform)
	a.noteIssueContext("arch", spec.Arch)
	a.noteIssueContext("installer_type", spec.InstallerType)
	a.noteIssueContext("file_ext", DetectFileExt(pos[0]))
	a.noteIssueContext("version", spec.Version)
	c, conf, err := a.newClient(true)
	if err != nil {
		return err
	}
	var keys *uploadKeys
	if !meta.dryRun {
		// Before creating anything, so a server that cannot honor --idempotency-key changes nothing.
		if keys, err = newUploadKeys(ctx, c, conf, meta.idempotencyKey); err != nil {
			return err
		}
	}
	productCreated, variantCreated := false, false
	var resolvedProduct *client.ProductSummary
	if targetVID == "" {
		if spec.Platform == "" {
			return &UsageError{Code: "AMBIGUOUS_PLATFORM", Message: fmt.Sprintf("cannot infer platform for %q; pass --platform", spec.FileName)}
		}
		detail, err := c.GetProduct(ctx, prodRef)
		if err != nil {
			if !isAPIStatus(err, 404, nil) || !meta.createMissing {
				return err
			}
			if meta.dryRun {
				return a.outputUploadDryRun(spec, prodRef, "create", "create")
			}
			pub := false
			prod, cErr := c.CreateProduct(ctx, client.ProductCreateInput{Name: prodRef, Slug: prodRef, Published: &pub})
			if cErr != nil {
				return cErr
			}
			productCreated, detail = true, &client.ProductDetail{Product: *prod}
		}
		p := detail.Product
		resolvedProduct = &p
		if m := MatchVariant(detail.Variants, spec); m != nil {
			targetVID = m.ID
		} else if !meta.createMissing {
			return &client.APIError{StatusCode: 404, Code: "VARIANT_NOT_FOUND", Message: fmt.Sprintf("no matching variant for %s/%s under %q", spec.Platform, valueOrDash(spec.Arch), detail.Product.Slug)}
		} else if meta.dryRun {
			return a.outputUploadDryRun(spec, detail.Product.Slug, "existing", "create")
		} else if v, cErr := createVariantForSpec(ctx, c, detail.Product, spec); cErr != nil {
			return cErr
		} else {
			targetVID, variantCreated = v.ID, true
		}
		if a.issueCtx != nil {
			a.issueCtx.ProductID = detail.Product.ID
		}
	}
	if a.issueCtx != nil && targetVID != "" {
		a.issueCtx.VariantID = targetVID
		a.noteIssueContext("variant_id", targetVID)
	}
	if meta.dryRun {
		return a.outputUploadDryRun(spec, prodRef, "existing", targetVID)
	}
	smart := useSmartUpload(meta.noSmart, spec)
	req := client.UploadRequest{
		VariantID: targetVID, FilePath: pos[0], Version: spec.Version, Build: spec.Build,
		Channel: spec.Channel, MinOS: spec.MinOS, Changelog: spec.Changelog, SparkleEdSignature: spec.SparkleEdSignature, Smart: smart, NoLANCache: meta.noLANCache, UpdateIcon: meta.updateIcon, OnProgress: a.progressPrinter(spec.FileName),
	}
	res, pending, err := keys.prepare(ctx, &req, meta.idempotencyKey.value)
	if err != nil {
		return err
	}
	if res == nil {
		if res, err = c.Upload(ctx, req); err != nil {
			return uploadFailed(err, pending)
		}
		a.finishProgress()
	}
	a.confirmUploads(pending)
	pageURL := res.URLs.Page
	releaseURL := res.URLs.ReleasePage
	if resolvedProduct != nil {
		pageURL = firstNonEmpty(pageURL, productPageURL(conf.Server, *resolvedProduct))
		releaseURL = firstNonEmpty(releaseURL, releasePageURL(conf.Server, *resolvedProduct, res.Release.ID))
	}
	res.URLs.Page = pageURL
	res.URLs.ReleasePage = releaseURL
	if a.Global.JSON {
		out := map[string]any{
			"product_created": productCreated, "variant_created": variantCreated, "smart_upload": smart, "replayed": res.Replayed,
			"app": res.App, "release": res.Release, "urls": res.URLs,
		}
		if pageURL != "" {
			out["page_url"] = pageURL
		}
		if releaseURL != "" {
			out["release_url"] = releaseURL
		}
		a.writeJSON(out)
		return nil
	}
	fmt.Fprintf(a.Stdout, "Uploaded %s -> release %s (%s build %d)\nPage URL:     %s\nRelease URL:  %s\n",
		spec.FileName, res.Release.ID, valueOrDash(res.Release.Version), res.Release.Build, pageURL, releaseURL)
	if res.Replayed {
		fmt.Fprintln(a.Stdout, replayedNote)
	}
	if res.Release.LANOnly {
		fmt.Fprintln(a.Stdout, lanOnlyNote)
	}
	return nil
}

const replayedNote = "An earlier attempt of this upload had already recorded this release; no new release was created."

// confirmUploads forgets the saved request keys of confirmed uploads. A key
// that cannot be removed only makes a later upload of the same package report
// this release again, so it is a warning.
func (a *App) confirmUploads(pending ...*pendingUpload) {
	for _, p := range pending {
		if err := p.done(); err != nil {
			fmt.Fprintf(a.Stderr, "warning: %v; delete %s before uploading this package again\n", err, p.path)
		}
	}
}

const lanOnlyNote = "Published through the office cache: office networks can install it now; it becomes public when the cache finishes uploading it to S3. Do not upload it again."

func createVariantForSpec(ctx context.Context, c *client.Client, product client.ProductSummary, s ArtifactSpec) (*client.Variant, error) {
	pub := true
	return c.CreateVariant(ctx, product.ID, client.VariantInput{
		Platform: s.Platform, Arch: s.Arch, InstallerType: s.InstallerType, Identifier: s.Identifier,
		DisplayName: firstNonEmpty(s.DisplayName, DefaultVariantDisplayName(product.Name, s)), MinOS: s.MinOS, Published: &pub,
	})
}

func (a *App) outputUploadDryRun(spec ArtifactSpec, productRef, productAction, variantAction string) error {
	return a.emit(
		map[string]any{"dry_run": true, "product": productRef, "product_action": productAction, "variant_action": variantAction, "artifact": spec},
		"[dry-run] Would upload %s (%s/%s %s) -> product=%s (%s), variant=%s\n",
		spec.FileName, spec.Platform, valueOrDash(spec.Arch), valueOrDash(spec.InstallerType), valueOrDash(productRef), productAction, variantAction,
	)
}

func loadPublishSpecs(manifest *ReleaseManifest, manifestBase, dirPath string, artifactFlags, posFiles []string, ver string, build int64, ch, minOS, notes, sparkleEdSignature string) ([]ArtifactSpec, error) {
	var specs []ArtifactSpec
	if manifest != nil {
		for _, ma := range manifest.Artifacts {
			fp := ma.File
			if !filepath.IsAbs(fp) {
				fp = filepath.Join(manifestBase, fp)
			}
			s := DetectArtifact(fp)
			if err := applySpecOverrides(&s, ma.Platform, ma.Arch, ma.InstallerType, "manifest"); err != nil {
				return nil, err
			}
			s.VariantID, s.DisplayName, s.Identifier = strings.TrimSpace(ma.VariantID), strings.TrimSpace(ma.DisplayName), strings.TrimSpace(ma.Identifier)
			s.MinOS, s.Version, s.Channel, s.Changelog = firstNonEmpty(ma.MinOS, minOS), firstNonEmpty(ma.Version, ver, s.Version), firstNonEmpty(ma.Channel, ch), firstNonEmpty(ma.Changelog, notes)
			s.SparkleEdSignature = firstNonEmpty(ma.SparkleEdSignature, sparkleEdSignature)
			if s.Build = ma.Build; s.Build == 0 {
				s.Build = build
			}
			specs = append(specs, s)
		}
	}
	if dirPath != "" {
		entries, err := os.ReadDir(dirPath)
		if err != nil {
			return nil, &UsageError{Code: "DIR_READ_ERROR", Message: err.Error()}
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") && IsSupportedInstallerFile(e.Name()) {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, n := range names {
			s := DetectArtifact(filepath.Join(dirPath, n))
			applySharedReleaseDefaults(&s, ver, build, ch, minOS, notes, sparkleEdSignature)
			specs = append(specs, s)
		}
	}
	for _, raw := range artifactFlags {
		s, err := ParseArtifactFlag(raw)
		if err != nil {
			return nil, err
		}
		applySharedReleaseDefaults(&s, ver, build, ch, minOS, notes, sparkleEdSignature)
		specs = append(specs, s)
	}
	for _, fp := range posFiles {
		s := DetectArtifact(fp)
		applySharedReleaseDefaults(&s, ver, build, ch, minOS, notes, sparkleEdSignature)
		specs = append(specs, s)
	}
	if len(specs) == 0 {
		return nil, &UsageError{Code: "NO_ARTIFACTS", Message: "no artifacts specified (pass file paths, --dir, --artifact, or --manifest)"}
	}
	for _, s := range specs {
		st, err := os.Stat(s.FilePath)
		if err != nil {
			return nil, &UsageError{Code: "FILE_NOT_FOUND", Message: fmt.Sprintf("artifact %q: %v", s.FilePath, err)}
		}
		if st.IsDir() {
			return nil, &UsageError{Code: "IS_DIRECTORY", Message: fmt.Sprintf("artifact %q is a directory (use --dir)", s.FilePath)}
		}
		if s.VariantID == "" && s.Platform == "" {
			return nil, &UsageError{Code: "AMBIGUOUS_PLATFORM", Message: fmt.Sprintf("cannot infer platform for %q; pass --artifact", s.FileName)}
		}
	}
	return specs, nil
}

func (a *App) runReleasePublish(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota release publish [flags] [files...]")
		return nil
	}
	fs := flag.NewFlagSet("release publish", flag.ContinueOnError)
	productName, description, dirPath, manifestPath, makePublic := fs.String("product-name", "", ""), fs.String("description", "", ""), fs.String("dir", "", ""), fs.String("manifest", "", ""), fs.Bool("public", false, "")
	var meta releaseMetaFlags
	bindReleaseMetaFlags(fs, &meta)
	var artifactFlags stringSliceFlag
	fs.Var(&artifactFlags, "artifact", "")
	posFiles, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if err := validRequestKey(meta.idempotencyKey, 128-publishKeySuffixLen); err != nil {
		return err
	}

	var manifest *ReleaseManifest
	manifestBase := ""
	if *manifestPath != "" {
		raw, err := os.ReadFile(*manifestPath)
		if err != nil {
			return &UsageError{Code: "MANIFEST_READ_ERROR", Message: err.Error()}
		}
		var m ReleaseManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return &UsageError{Code: "MANIFEST_PARSE_ERROR", Message: err.Error()}
		}
		manifest, manifestBase = &m, filepath.Dir(*manifestPath)
	}
	effProd, effName, effDesc := strings.TrimSpace(meta.product), strings.TrimSpace(*productName), *description
	effVer, effBuild, effChan, effMinOS := strings.TrimSpace(meta.version), meta.build, strings.TrimSpace(meta.channel), strings.TrimSpace(meta.minOS)
	effCreate, effPublic, effNotes, effNotesFile := meta.createMissing, *makePublic, meta.changelog, meta.changelogFile
	effSparkleEdSignature := meta.sparkleEdSignature
	if manifest != nil {
		effProd, effName, effDesc = firstNonEmpty(effProd, manifest.Product), firstNonEmpty(effName, manifest.ProductName), firstNonEmpty(effDesc, manifest.Description)
		effVer, effChan, effMinOS = firstNonEmpty(effVer, manifest.Version), firstNonEmpty(effChan, manifest.Channel), firstNonEmpty(effMinOS, manifest.MinOS)
		if effBuild == 0 {
			effBuild = manifest.Build
		}
		effCreate, effPublic = effCreate || manifest.CreateMissing, effPublic || manifest.Public
		if effNotes == "" && effNotesFile == "" {
			effNotes, effNotesFile = manifest.Changelog, manifest.ChangelogFile
			if effNotesFile != "" && !filepath.IsAbs(effNotesFile) {
				effNotesFile = filepath.Join(manifestBase, effNotesFile)
			}
		}
		effSparkleEdSignature = firstNonEmpty(effSparkleEdSignature, manifest.SparkleEdSignature)
	}
	if effProd == "" {
		return &UsageError{Code: "MISSING_PRODUCT", Message: "--product <id|slug> is required"}
	}
	a.beginIssueWatch(issuereport.OperationPublish)
	a.noteIssueContext("product", effProd)
	a.noteIssueContext("version", effVer)
	sharedNotes, err := loadChangelog(effNotes, effNotesFile)
	if err != nil {
		return err
	}
	specs, err := loadPublishSpecs(manifest, manifestBase, *dirPath, artifactFlags, posFiles, effVer, effBuild, effChan, effMinOS, sharedNotes, effSparkleEdSignature)
	if err != nil {
		return err
	}

	c, res, err := a.newClient(true)
	if err != nil {
		return err
	}
	productExists := true
	detail, err := c.GetProduct(ctx, effProd)
	if err != nil {
		if !isAPIStatus(err, 404, nil) {
			return err
		}
		productExists = false
		if !effCreate {
			return &client.APIError{StatusCode: 404, Code: "PRODUCT_NOT_FOUND", Message: fmt.Sprintf("product %q not found; pass --create-missing", effProd)}
		}
	}
	type plannedItem struct {
		Spec          ArtifactSpec `json:"artifact"`
		VariantAction string       `json:"variant_action"`
		VariantID     string       `json:"variant_id,omitempty"`
		SmartUpload   bool         `json:"smart_upload"`
	}
	var existingVariants []client.Variant
	if productExists && detail != nil {
		existingVariants = append(existingVariants, detail.Variants...)
	}
	planItems := make([]plannedItem, 0, len(specs))
	for _, s := range specs {
		smart := useSmartUpload(meta.noSmart, s)
		if s.VariantID != "" {
			planItems = append(planItems, plannedItem{s, "existing", s.VariantID, smart})
		} else if m := MatchVariant(existingVariants, s); m != nil {
			planItems = append(planItems, plannedItem{s, "existing", m.ID, smart})
		} else if effCreate {
			planItems = append(planItems, plannedItem{s, "create", "", smart})
		} else {
			return &client.APIError{StatusCode: 404, Code: "VARIANT_NOT_FOUND", Message: fmt.Sprintf("no variant matching %s/%s under %q; pass --create-missing", s.Platform, valueOrDash(s.Arch), effProd)}
		}
	}
	productAction := "existing"
	if !productExists {
		productAction = "create"
	}
	if meta.dryRun {
		if !a.Global.JSON {
			fmt.Fprintf(a.Stdout, "[dry-run] Product: %s (%s), publish_after=%v\n", effProd, productAction, effPublic)
		}
		rows := make([][]any, 0, len(planItems))
		for _, it := range planItems {
			rows = append(rows, []any{it.Spec.FileName, it.Spec.Platform, valueOrDash(it.Spec.Arch), valueOrDash(it.Spec.InstallerType), valueOrDash(it.Spec.Version), firstNonEmpty(it.VariantID, "<create>"), it.SmartUpload})
		}
		return a.emitTable(map[string]any{"dry_run": true, "product": effProd, "product_action": productAction, "will_publish_product": effPublic, "items": planItems}, "", "FILE\tPLATFORM\tARCH\tTYPE\tVERSION\tVARIANT\tSMART", rows, "%s\t%s\t%s\t%s\t%s\t%s\t%v")
	}

	keys, err := newUploadKeys(ctx, c, res, meta.idempotencyKey)
	if err != nil {
		return err
	}
	productCreated := false
	var product client.ProductSummary
	if !productExists {
		pub := false
		in := client.ProductCreateInput{Name: firstNonEmpty(effName, effProd), Slug: effProd, Published: &pub}
		if effDesc != "" {
			in.Description = &effDesc
		}
		created, err := c.CreateProduct(ctx, in)
		if err != nil {
			return err
		}
		product, productCreated, existingVariants = *created, true, nil
	} else {
		product = detail.Product
	}

	type publishItemResult struct {
		File           string `json:"file"`
		Platform       string `json:"platform"`
		Arch           string `json:"arch,omitempty"`
		InstallerType  string `json:"installer_type,omitempty"`
		VariantID      string `json:"variant_id,omitempty"`
		VariantCreated bool   `json:"variant_created"`
		Success        bool   `json:"success"`
		Error          string `json:"error,omitempty"`
		ReleaseID      string `json:"release_id,omitempty"`
		Version        string `json:"version,omitempty"`
		Build          int64  `json:"build,omitempty"`
		ReleaseURL     string `json:"release_url,omitempty"`
		LANOnly        bool   `json:"lan_only,omitempty"`
		Replayed       bool   `json:"replayed,omitempty"`
	}
	results := make([]publishItemResult, len(planItems))
	type missingVariantGroup struct {
		spec       ArtifactSpec
		firstIdx   int
		memberIdxs []int
		variant    *client.Variant
		err        error
	}
	var missingGroups []*missingVariantGroup
	var plannedVariants []client.Variant
	for i, it := range planItems {
		results[i] = publishItemResult{File: it.Spec.FileName, Platform: it.Spec.Platform, Arch: it.Spec.Arch, InstallerType: it.Spec.InstallerType, VariantID: it.VariantID}
		if results[i].VariantID != "" {
			continue
		}
		if m := MatchVariant(existingVariants, it.Spec); m != nil {
			results[i].VariantID = m.ID
			continue
		}
		if m := MatchVariant(plannedVariants, it.Spec); m != nil {
			// Reuse the pending creation whose synthetic ID holds its group index.
			for _, g := range missingGroups {
				if fmt.Sprintf("pending_%d", g.firstIdx) == m.ID {
					g.memberIdxs = append(g.memberIdxs, i)
					break
				}
			}
			continue
		}
		g := &missingVariantGroup{spec: it.Spec, firstIdx: i, memberIdxs: []int{i}}
		missingGroups = append(missingGroups, g)
		plannedVariants = append(plannedVariants, client.Variant{
			ID:            fmt.Sprintf("pending_%d", i),
			Platform:      it.Spec.Platform,
			Arch:          it.Spec.Arch,
			InstallerType: it.Spec.InstallerType,
		})
	}

	// Create distinct missing variants concurrently while simultaneously
	// computing file SHA-256 hashes in parallel across CPU cores when upload
	// receipts are enabled.
	type fileHashResult struct {
		sum string
		err error
	}
	var (
		fileHashes   map[string]fileHashResult
		fileHashesMu sync.Mutex
		prepWG       sync.WaitGroup
	)
	if len(missingGroups) > 0 {
		vSem := make(chan struct{}, 4)
		for _, g := range missingGroups {
			prepWG.Add(1)
			go func(g *missingVariantGroup) {
				defer prepWG.Done()
				vSem <- struct{}{}
				defer func() { <-vSem }()
				g.variant, g.err = createVariantForSpec(ctx, c, product, g.spec)
			}(g)
		}
	}
	if keys.receipts {
		uniquePaths := make([]string, 0, len(planItems))
		seenPaths := make(map[string]struct{}, len(planItems))
		for _, it := range planItems {
			if _, ok := seenPaths[it.Spec.FilePath]; !ok {
				seenPaths[it.Spec.FilePath] = struct{}{}
				uniquePaths = append(uniquePaths, it.Spec.FilePath)
			}
		}
		fileHashes = make(map[string]fileHashResult, len(uniquePaths))
		hashWorkers := max(1, min(4, runtime.NumCPU()))
		hSem := make(chan struct{}, hashWorkers)
		for _, fp := range uniquePaths {
			prepWG.Add(1)
			go func(path string) {
				defer prepWG.Done()
				hSem <- struct{}{}
				defer func() { <-hSem }()
				sum, hErr := fileSHA256(path)
				fileHashesMu.Lock()
				fileHashes[path] = fileHashResult{sum: sum, err: hErr}
				fileHashesMu.Unlock()
			}(fp)
		}
	}
	prepWG.Wait()

	for _, g := range missingGroups {
		if g.err != nil {
			for _, idx := range g.memberIdxs {
				results[idx].Error = "create variant: " + g.err.Error()
			}
			continue
		}
		results[g.firstIdx].VariantID, results[g.firstIdx].VariantCreated = g.variant.ID, true
		for _, idx := range g.memberIdxs[1:] {
			results[idx].VariantID = g.variant.ID
		}
		existingVariants = append(existingVariants, *g.variant)
	}

	// Request keys stay saved until the whole command is confirmed, so that
	// running it again reports the uploads that went through instead of
	// uploading them again. Duplicate entries for the same upload share one
	// prepare and one upload (including 410 RELEASE_DELETED), so a single run
	// never uploads a duplicate twice or re-uploads after a 410.
	type batchOp struct {
		req         client.UploadRequest
		explicitKey string
		identity    string
		fileName    string
		items       []int
		recorded    *client.UploadResult
		pending     *pendingUpload
		res         *client.UploadResult
		err         error
	}
	var derivedKeys []string
	if meta.idempotencyKey.set {
		paths := make([]string, len(planItems))
		for i, it := range planItems {
			paths[i] = it.Spec.FilePath
		}
		derivedKeys = publishKeys(meta.idempotencyKey.value, paths)
	}
	var ops []batchOp
	opByKey := map[string]int{}
	for i, it := range planItems {
		if results[i].VariantID == "" {
			continue
		}
		req := client.UploadRequest{
			VariantID: results[i].VariantID, FilePath: it.Spec.FilePath, Version: it.Spec.Version, Build: it.Spec.Build,
			Channel: it.Spec.Channel, MinOS: it.Spec.MinOS, Changelog: it.Spec.Changelog, SparkleEdSignature: it.Spec.SparkleEdSignature, Smart: it.SmartUpload, NoLANCache: meta.noLANCache, UpdateIcon: meta.updateIcon,
		}
		var explicitKey, identity, opKey string
		if keys.receipts {
			hr := fileHashes[req.FilePath]
			if hr.err != nil {
				results[i].Error = hr.err.Error()
				continue
			}
			sum := hr.sum
			req.SourceSHA256 = sum
			identity = keys.uploadIdentity(&req, sum)
			if meta.idempotencyKey.set {
				explicitKey = derivedKeys[i]
				opKey = results[i].VariantID + "\x00" + explicitKey
			} else {
				opKey = identity
			}
		} else {
			absPath, err := filepath.Abs(req.FilePath)
			if err != nil {
				absPath = filepath.Clean(req.FilePath)
			}
			id, _ := json.Marshal([]any{req.VariantID, absPath, req.Smart, req.Version, req.Build, req.Channel, req.MinOS, req.Changelog, req.SparkleEdSignature})
			opKey = string(id)
		}
		if idx, exists := opByKey[opKey]; exists {
			if explicitKey != "" && ops[idx].identity != identity {
				return &UsageError{
					Code:    "DUPLICATE_IDEMPOTENCY_KEY",
					Message: fmt.Sprintf("artifacts %q and %q derive the same --idempotency-key for variant %s with different upload parameters; use distinct paths or separate commands", ops[idx].req.FilePath, req.FilePath, results[i].VariantID),
				}
			}
			ops[idx].items = append(ops[idx].items, i)
			continue
		}
		opByKey[opKey] = len(ops)
		ops = append(ops, batchOp{req: req, explicitKey: explicitKey, identity: identity, fileName: it.Spec.FileName, items: []int{i}})
	}

	var pending []*pendingUpload
	for i := range ops {
		op := &ops[i]
		op.recorded, op.pending, op.err = keys.prepare(ctx, &op.req, op.explicitKey)
		if op.pending != nil {
			pending = append(pending, op.pending)
		}
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range ops {
		op := &ops[i]
		if op.err != nil {
			continue
		}
		if op.recorded != nil {
			op.res = op.recorded
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(op *batchOp) {
			defer func() { <-sem; wg.Done() }()
			req := op.req
			if len(ops) == 1 {
				req.OnProgress = a.progressPrinter(op.fileName)
			}
			up, upErr := c.Upload(ctx, req)
			if req.OnProgress != nil {
				a.finishProgress()
			}
			if upErr != nil {
				op.err = uploadFailed(upErr, op.pending)
				return
			}
			op.res = up
		}(op)
	}
	wg.Wait()

	firstPageURL := ""
	for i := range ops {
		op := &ops[i]
		for _, idx := range op.items {
			if op.err != nil {
				results[idx].Error = op.err.Error()
				continue
			}
			up := op.res
			firstPageURL = firstNonEmpty(firstPageURL, up.URLs.Page)
			results[idx].Success, results[idx].ReleaseID, results[idx].Version, results[idx].Build = true, up.Release.ID, up.Release.Version, up.Release.Build
			results[idx].ReleaseURL, results[idx].LANOnly, results[idx].Replayed = firstNonEmpty(up.URLs.ReleasePage, releasePageURL(res.Server, product, up.Release.ID)), up.Release.LANOnly, up.Replayed
		}
	}

	succeeded, failed := 0, 0
	for _, r := range results {
		if r.Success {
			succeeded++
		} else {
			failed++
		}
	}
	var publishErr error
	if effPublic && failed == 0 && !product.Published {
		pub := true
		if updated, err := c.UpdateProduct(ctx, product.ID, client.ProductUpdateInput{Published: &pub}); err != nil {
			retry := fmt.Sprintf("retry only `aota product publish %s`", product.ID)
			if keys.receipts {
				retry = "run the same command again: it reports the uploaded artifacts without uploading them again, then publishes the product"
			}
			publishErr = &PartialError{Code: "PRODUCT_PUBLISH_FAILED", Message: fmt.Sprintf("all artifacts uploaded, but publication could not be confirmed: %v; %s", err, retry)}
		} else {
			product = *updated
		}
	}
	if failed == 0 && publishErr == nil {
		a.confirmUploads(pending...)
	}
	pageURL := firstNonEmpty(firstPageURL, productPageURL(res.Server, product))
	summary := map[string]any{"product": product, "product_created": productCreated, "product_published": product.Published, "page_url": pageURL, "total": len(results), "succeeded": succeeded, "failed": failed, "results": results}
	var retErr error
	if failed > 0 && succeeded > 0 {
		retErr = &PartialError{Code: "PARTIAL_PUBLISH", Message: fmt.Sprintf("%d of %d artifacts failed to upload", failed, len(results))}
	} else if failed > 0 {
		retErr = &client.APIError{StatusCode: 500, Code: "PUBLISH_FAILED", Message: fmt.Sprintf("all %d artifacts failed to upload", failed)}
	} else {
		retErr = publishErr
	}
	if retErr != nil {
		if a.issueCtx != nil {
			a.issueCtx.ProductID = product.ID
		}
		a.noteIssueContext("uploaded", fmt.Sprintf("%d/%d", succeeded, len(results)))
		var failedItems []string
		for _, r := range results {
			if !r.Success && r.Error != "" {
				failedItems = append(failedItems, fmt.Sprintf("%s/%s (%s): %s", r.Platform, valueOrDash(r.Arch), valueOrDash(r.InstallerType), r.Error))
			}
		}
		if len(failedItems) > 0 {
			a.noteIssueContext("failed_items", strings.Join(failedItems, "; "))
		}
		code, statusCode, exitCode := "ERROR", 0, client.ExitGeneral
		var apiErr *client.APIError
		var partialErr *PartialError
		switch {
		case errors.As(retErr, &partialErr):
			code, exitCode = firstNonEmpty(partialErr.Code, "PARTIAL_FAILURE"), client.ExitPartial
		case errors.As(retErr, &apiErr):
			code, statusCode, exitCode = apiErr.Code, apiErr.StatusCode, apiErr.ExitCode()
		}
		if fb := a.detectAndRecordCLIIssue(code, retErr.Error(), statusCode, exitCode, false); fb != nil {
			summary["issue_report"] = fb
		}
	}
	if a.Global.JSON {
		a.writeJSONResult(failed == 0 && publishErr == nil, summary)
	} else {
		fmt.Fprintf(a.Stdout, "Product: %s (%s) — %s\nPublished: %v | Uploaded: %d/%d\n\n", product.Name, product.ID, pageURL, product.Published, succeeded, len(results))
		rows := make([][]any, 0, len(results))
		lanOnly := false
		for _, r := range results {
			st, det := "OK", r.ReleaseURL
			if !r.Success {
				st, det = "FAIL", r.Error
			} else if r.LANOnly {
				st, lanOnly = "OK (office only)", true
			}
			rows = append(rows, []any{st, r.Platform, valueOrDash(r.Arch), valueOrDash(r.ReleaseID), valueOrDash(r.Version), r.File, det})
		}
		_ = a.emitTable(nil, "", "STATUS\tPLATFORM\tARCH\tRELEASE\tVERSION\tFILE\tDETAIL", rows, "%s\t%s\t%s\t%s\t%s\t%s\t%s")
		if lanOnly {
			fmt.Fprintln(a.Stdout, "\n"+lanOnlyNote)
		}
	}
	return retErr
}

func applySharedReleaseDefaults(s *ArtifactSpec, version string, build int64, channel, minOS, changelog, sparkleEdSignature string) {
	s.Version, s.Channel, s.MinOS, s.Changelog = firstNonEmpty(version, s.Version), firstNonEmpty(channel, s.Channel), firstNonEmpty(minOS, s.MinOS), firstNonEmpty(changelog, s.Changelog)
	s.SparkleEdSignature = firstNonEmpty(sparkleEdSignature, s.SparkleEdSignature)
	if build > 0 {
		s.Build = build
	}
}

func loadChangelog(inline, filePath string) (string, error) {
	if filePath == "" {
		return inline, nil
	}
	b, err := os.ReadFile(filePath)
	if err != nil {
		return "", &UsageError{Code: "CHANGELOG_READ_ERROR", Message: err.Error()}
	}
	return strings.TrimSpace(string(b)), nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func (a *App) progressPrinter(label string) func(sent, total int64) {
	if a.Global.JSON || a.Global.Quiet {
		return nil
	}
	var lastPct int64 = -1
	return func(sent, total int64) {
		if total > 0 {
			if pct := sent * 100 / total; pct != lastPct && (pct == 100 || pct-lastPct >= 10) {
				lastPct = pct
				fmt.Fprintf(a.Stderr, "\rUploading %s: %d%% (%d/%d bytes)", label, pct, sent, total)
			}
		}
	}
}

func (a *App) finishProgress() {
	if !a.Global.JSON && !a.Global.Quiet {
		fmt.Fprintln(a.Stderr)
	}
}
