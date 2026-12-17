package cli

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const defaultUpdateRepo = "Ahua9527/AOTA"
const defaultUpdateBaseURL = "https://github.com"

func (a *App) runUpdate(ctx context.Context, args []string) error {
	const usage = "aota update [--version <vX.Y.Z|latest>] [--check] [--force] [--skip-skill] [--skill-target auto|agents|claude|codex|cursor|magpie|all] [--skill-dir <path>] [--repo <owner/repo>] [--json]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	versionFlag := fs.String("version", "latest", "")
	checkOnly := fs.Bool("check", false, "")
	force := fs.Bool("force", false, "")
	skipSkill := fs.Bool("skip-skill", false, "")
	skillTarget := fs.String("skill-target", "auto", "")
	skillDir := fs.String("skill-dir", "", "")
	repoFlag := fs.String("repo", "", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	if !*skipSkill {
		if _, err := resolveSkillInstallDirs(*skillTarget, *skillDir); err != nil {
			return err
		}
	}
	repo := strings.Trim(firstNonEmpty(*repoFlag, os.Getenv("AOTA_UPDATE_REPO"), defaultUpdateRepo), "/")
	if !strings.Contains(repo, "/") {
		return &UsageError{Code: "INVALID_FLAGS", Message: "invalid --repo (expected owner/repo)"}
	}
	baseURL := strings.TrimRight(firstNonEmpty(os.Getenv("AOTA_UPDATE_BASE_URL"), defaultUpdateBaseURL), "/")

	asset, binName, err := releaseAssetForPlatform(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return err
	}
	exePath, err := a.resolveExecutablePath()
	if err != nil {
		return err
	}

	httpClient := &http.Client{Timeout: 5 * time.Minute}
	targetTag, err := resolveReleaseTag(ctx, httpClient, baseURL, repo, *versionFlag)
	if err != nil {
		return err
	}

	current := strings.TrimSpace(a.Version)
	upToDate := current != "" && current != "dev" && normalizeVersion(current) == normalizeVersion(targetTag)
	updateAvailable := !upToDate

	if *checkOnly {
		payload := map[string]any{
			"current_version":  current,
			"target_version":   targetTag,
			"update_available": updateAvailable,
			"repo":             repo,
			"asset":            asset,
			"executable":       exePath,
		}
		if updateAvailable {
			return a.emit(payload, "Update available: %s -> %s (%s)\nRun `aota update` to upgrade CLI and skills.\n", valueOrDash(current), targetTag, asset)
		}
		return a.emit(payload, "aota %s is already up to date.\n", targetTag)
	}

	binaryUpdated := false
	var archiveSHA string
	if updateAvailable || *force {
		sumsURL := fmt.Sprintf("%s/%s/releases/download/%s/SHA256SUMS", baseURL, repo, targetTag)
		expectedSHA, err := fetchExpectedSHA256(ctx, httpClient, sumsURL, asset)
		if err != nil {
			return err
		}
		archiveURL := fmt.Sprintf("%s/%s/releases/download/%s/%s", baseURL, repo, targetTag, asset)
		tmpArchive, gotSHA, err := downloadAndHash(ctx, httpClient, archiveURL)
		if err != nil {
			return err
		}
		defer os.Remove(tmpArchive)
		if !strings.EqualFold(gotSHA, expectedSHA) {
			return fmt.Errorf("SHA-256 mismatch for %s: expected %s, got %s", asset, expectedSHA, gotSHA)
		}
		archiveSHA = gotSHA

		tmpBin, err := extractBinaryNearTarget(tmpArchive, asset, binName, filepath.Dir(exePath))
		if err != nil {
			return err
		}
		defer os.Remove(tmpBin)

		if err := replaceExecutable(tmpBin, exePath); err != nil {
			return fmt.Errorf("replace %s: %w", exePath, err)
		}
		binaryUpdated = true
	}

	skillUpdated := false
	var skillDirs []string
	if !*skipSkill {
		if binaryUpdated {
			skillDirs, err = a.installSkillsViaBinary(ctx, exePath, *skillTarget, *skillDir)
		} else {
			skillDirs, err = installEmbeddedSkills(*skillTarget, *skillDir)
		}
		if err != nil {
			return fmt.Errorf("update skill: %w", err)
		}
		skillUpdated = true
	}

	payload := map[string]any{
		"current_version":  current,
		"target_version":   targetTag,
		"binary_updated":   binaryUpdated,
		"skill_updated":    skillUpdated,
		"executable":       exePath,
		"asset":            asset,
		"repo":             repo,
		"skill_dirs":       skillDirs,
		"update_available": updateAvailable,
	}
	if archiveSHA != "" {
		payload["sha256"] = archiveSHA
	}

	var b strings.Builder
	if binaryUpdated {
		fmt.Fprintf(&b, "Updated aota CLI: %s -> %s (%s)\n", valueOrDash(current), targetTag, exePath)
	} else {
		fmt.Fprintf(&b, "aota CLI %s is already up to date (%s)\n", targetTag, exePath)
	}
	if skillUpdated {
		fmt.Fprintf(&b, "Updated AOTA skill in %s\n", strings.Join(skillDirs, ", "))
	}
	return a.emit(payload, "%s", b.String())
}

func (a *App) resolveExecutablePath() (string, error) {
	if a.updateExecPath != "" {
		return a.updateExecPath, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve current executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}

func (a *App) installSkillsViaBinary(ctx context.Context, exePath, target, dir string) ([]string, error) {
	if a.updateSkillRunner != nil {
		return a.updateSkillRunner(ctx, exePath, target, dir)
	}
	cmdArgs := []string{"skill", "install", "--target", target, "--force", "--json"}
	if strings.TrimSpace(dir) != "" {
		cmdArgs = append(cmdArgs, "--dir", strings.TrimSpace(dir))
	}
	cmd := exec.CommandContext(ctx, exePath, cmdArgs...)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("%s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, err
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			InstalledDirs []string `json:"installed_dirs"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &env); err == nil && env.OK && len(env.Data.InstalledDirs) > 0 {
		return env.Data.InstalledDirs, nil
	}
	return resolveSkillInstallDirs(target, dir)
}

func installEmbeddedSkills(target, dir string) ([]string, error) {
	destDirs, err := resolveSkillInstallDirs(target, dir)
	if err != nil {
		return nil, err
	}
	for _, destDir := range destDirs {
		if _, err := writeEmbeddedSkill(destDir); err != nil {
			return nil, fmt.Errorf("install skill to %s: %w", destDir, err)
		}
	}
	return destDirs, nil
}

func normalizeVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

func releaseAssetForPlatform(goos, goarch string) (asset, binName string, err error) {
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", "", fmt.Errorf("unsupported CPU architecture %q", goarch)
	}
	switch goos {
	case "darwin", "linux":
		return fmt.Sprintf("aota-%s-%s.tar.gz", goos, goarch), "aota", nil
	case "windows":
		return fmt.Sprintf("aota-windows-%s.zip", goarch), "aota.exe", nil
	default:
		return "", "", fmt.Errorf("unsupported operating system %q", goos)
	}
}

func resolveReleaseTag(ctx context.Context, client *http.Client, baseURL, repo, version string) (string, error) {
	v := strings.TrimSpace(version)
	if v != "" && !strings.EqualFold(v, "latest") {
		if !strings.HasPrefix(v, "v") {
			v = "v" + v
		}
		return v, nil
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/%s/releases/latest", baseURL, repo), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "aota-cli")
	resp, err := noRedirect.Do(req)
	if err != nil {
		return "", fmt.Errorf("check latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		loc := resp.Header.Get("Location")
		if idx := strings.LastIndex(loc, "/tag/"); idx >= 0 {
			tag := strings.TrimSpace(strings.Split(loc[idx+len("/tag/"):], "?")[0])
			if tag != "" {
				return tag, nil
			}
		}
		return "", fmt.Errorf("could not parse latest release tag from redirect %q", loc)
	}
	if resp.StatusCode == http.StatusOK {
		var body struct {
			TagName string `json:"tag_name"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err == nil && strings.TrimSpace(body.TagName) != "" {
			return strings.TrimSpace(body.TagName), nil
		}
	}
	return "", fmt.Errorf("failed to resolve latest release (HTTP %d)", resp.StatusCode)
}

func fetchExpectedSHA256(ctx context.Context, client *http.Client, sumsURL, asset string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "aota-cli")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download SHA256SUMS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download SHA256SUMS failed (HTTP %d)", resp.StatusCode)
	}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 2 && strings.TrimPrefix(fields[1], "*") == asset {
			return strings.ToLower(fields[0]), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("SHA256SUMS does not contain %s", asset)
}

func downloadAndHash(ctx context.Context, client *http.Client, rawURL string) (path string, sum string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "aota-cli")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download release archive: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download release archive failed (HTTP %d)", resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", "aota-update-*")
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), resp.Body); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", "", err
	}
	return tmp.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

func extractBinaryNearTarget(archivePath, asset, binName, targetDir string) (string, error) {
	tmp, err := os.CreateTemp(targetDir, ".aota-update-*")
	if err != nil {
		return "", fmt.Errorf("create temp binary in %s: %w", targetDir, err)
	}
	tmpPath := tmp.Name()
	cleanup := func(e error) (string, error) {
		tmp.Close()
		os.Remove(tmpPath)
		return "", e
	}

	if strings.HasSuffix(asset, ".zip") {
		zr, err := zip.OpenReader(archivePath)
		if err != nil {
			return cleanup(fmt.Errorf("open zip archive: %w", err))
		}
		defer zr.Close()
		found := false
		for _, f := range zr.File {
			if filepath.Base(f.Name) == binName && !f.FileInfo().IsDir() {
				rc, err := f.Open()
				if err != nil {
					return cleanup(err)
				}
				_, err = io.Copy(tmp, rc)
				rc.Close()
				if err != nil {
					return cleanup(err)
				}
				found = true
				break
			}
		}
		if !found {
			return cleanup(fmt.Errorf("binary %q not found in %s", binName, asset))
		}
	} else {
		f, err := os.Open(archivePath)
		if err != nil {
			return cleanup(err)
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return cleanup(fmt.Errorf("open gzip archive: %w", err))
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		found := false
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return cleanup(fmt.Errorf("read tar archive: %w", err))
			}
			if hdr.Typeflag == tar.TypeReg && filepath.Base(hdr.Name) == binName {
				if _, err := io.Copy(tmp, tr); err != nil {
					return cleanup(err)
				}
				found = true
				break
			}
		}
		if !found {
			return cleanup(fmt.Errorf("binary %q not found in %s", binName, asset))
		}
	}

	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			os.Remove(tmpPath)
			return "", err
		}
	}
	return tmpPath, nil
}

func replaceExecutable(tmpBin, exePath string) error {
	if runtime.GOOS == "windows" {
		oldPath := exePath + ".old"
		_ = os.Remove(oldPath)
		if err := os.Rename(exePath, oldPath); err != nil {
			return err
		}
		if err := os.Rename(tmpBin, exePath); err != nil {
			_ = os.Rename(oldPath, exePath)
			return err
		}
		return nil
	}
	return os.Rename(tmpBin, exePath)
}
