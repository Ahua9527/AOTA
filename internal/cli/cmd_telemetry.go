package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/Ahua9527/AOTA/internal/client"
)

func (a *App) runTelemetry(ctx context.Context, args []string) error {
	return a.dispatch(args, "telemetry", "aota telemetry <funnel|issues|trace> [flags]", map[string]func([]string) error{
		"funnel": func(r []string) error { return a.runTelemetryFunnel(ctx, r) },
		"issues": func(r []string) error { return a.runTelemetryIssues(ctx, r) },
		"trace":  func(r []string) error { return a.runTelemetryTrace(ctx, r) },
	})
}

func parseTelemetrySummaryFlags(name string, args []string) (client.TelemetrySummaryOptions, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	product := fs.String("product", "", "")
	variant := fs.String("variant", "", "")
	release := fs.String("release", "", "")
	platform := fs.String("platform", "", "")
	days := fs.String("days", "", "")
	from := fs.String("from", "", "")
	to := fs.String("to", "", "")
	if _, err := parseFlagsInterspersed(fs, args); err != nil {
		return client.TelemetrySummaryOptions{}, err
	}
	return client.TelemetrySummaryOptions{
		ProductID: strings.TrimSpace(*product),
		VariantID: strings.TrimSpace(*variant),
		ReleaseID: strings.TrimSpace(*release),
		Platform:  strings.TrimSpace(*platform),
		Days:      strings.TrimSpace(*days),
		From:      strings.TrimSpace(*from),
		To:        strings.TrimSpace(*to),
	}, nil
}

func formatTelemetryDurationMs(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	d := time.Duration(ms) * time.Millisecond
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	if d < time.Hour {
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		return fmt.Sprintf("%dm%02ds", mins, secs)
	}
	hrs := int(d / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	return fmt.Sprintf("%dh%02dm", hrs, mins)
}

func (a *App) runTelemetryFunnel(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota telemetry funnel [--product <id|slug>] [--variant <id>] [--release <id>] [--platform <p>] [--days <n|all>] [--from YYYY-MM-DD] [--to YYYY-MM-DD]")
		return nil
	}
	opts, err := parseTelemetrySummaryFlags("telemetry funnel", args)
	if err != nil {
		return err
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	data, err := c.TelemetrySummary(ctx, opts)
	if err != nil {
		return err
	}
	if a.Global.JSON {
		a.writeJSON(data)
		return nil
	}

	windowDesc := "all time"
	if data.Window.From != "" && data.Window.To != "" {
		windowDesc = data.Window.From + " .. " + data.Window.To
	} else if data.Window.From != "" {
		windowDesc = "since " + data.Window.From
	} else if data.Window.Days > 0 {
		windowDesc = fmt.Sprintf("last %d days", data.Window.Days)
	}
	fmt.Fprintf(a.Stdout, "Install Telemetry (%s): %d sessions, %d events\n\n", windowDesc, data.Window.TotalSessions, data.Window.TotalEvents)

	tw := a.newTabWriter()
	fmt.Fprintln(tw, "STAGE\tSESSIONS\tEVENTS\tSTEP %\tTOTAL %")
	for _, s := range data.Funnel {
		fmt.Fprintf(tw, "%s\t%d\t%d\t%.1f%%\t%.1f%%\n", s.Key, s.Sessions, s.Events, s.RateFromPrev, s.RateFromStart)
	}
	_ = tw.Flush()

	latRows := []struct {
		name string
		st   client.TelemetryLatencyStat
	}{
		{"profile_install", data.Latencies.ProfileInstall},
		{"admin_approval", data.Latencies.AdminApproval},
		{"resign", data.Latencies.Resign},
		{"install_to_download", data.Latencies.InstallToDownload},
		{"lan_probe", data.Latencies.LANProbe},
	}
	hasLat := false
	for _, r := range latRows {
		if r.st.Samples > 0 {
			hasLat = true
			break
		}
	}
	if hasLat {
		fmt.Fprintln(a.Stdout, "\nStage Latencies:")
		tw = a.newTabWriter()
		fmt.Fprintln(tw, "STAGE\tSAMPLES\tMEDIAN\tP90")
		for _, r := range latRows {
			if r.st.Samples > 0 {
				fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", r.name, r.st.Samples, formatTelemetryDurationMs(r.st.MedianMs), formatTelemetryDurationMs(r.st.P90Ms))
			}
		}
		_ = tw.Flush()
	}

	if len(data.Blockers) > 0 || len(data.Failures) > 0 || data.Feedback.Total > 0 {
		fmt.Fprintf(a.Stdout, "\nDiagnostics: %d blocker types, %d failure types, %d user feedback reports (run `aota telemetry issues` for details)\n",
			len(data.Blockers), len(data.Failures), data.Feedback.Total)
	}
	return nil
}

func (a *App) runTelemetryIssues(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota telemetry issues [--product <id|slug>] [--variant <id>] [--release <id>] [--platform <p>] [--days <n|all>] [--from YYYY-MM-DD] [--to YYYY-MM-DD]")
		return nil
	}
	opts, err := parseTelemetrySummaryFlags("telemetry issues", args)
	if err != nil {
		return err
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	data, err := c.TelemetrySummary(ctx, opts)
	if err != nil {
		return err
	}
	if a.Global.JSON {
		a.writeJSON(map[string]any{
			"window":   data.Window,
			"blockers": data.Blockers,
			"failures": data.Failures,
			"friction": data.Friction,
			"feedback": data.Feedback,
		})
		return nil
	}

	printBuckets := func(title string, items []client.TelemetryBucket) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(a.Stdout, "%s:\n", title)
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "CODE\tEVENTS\tSESSIONS")
		for _, b := range items {
			fmt.Fprintf(tw, "%s\t%d\t%d\n", b.Code, b.Count, b.Sessions)
		}
		_ = tw.Flush()
		fmt.Fprintln(a.Stdout)
	}

	if len(data.Blockers) == 0 && len(data.Failures) == 0 && len(data.Friction) == 0 && data.Feedback.Total == 0 {
		fmt.Fprintln(a.Stdout, "No blockers, failures, friction signals, or user feedback recorded in this window.")
		return nil
	}
	printBuckets("Page Blockers", data.Blockers)
	printBuckets("Server & Registration Failures", data.Failures)
	printBuckets("Retry & Friction Signals", data.Friction)
	printBuckets("User Issue Feedback", data.Feedback.ByCode)

	if len(data.Feedback.Recent) > 0 {
		fmt.Fprintln(a.Stdout, "Recent Feedback Reports:")
		tw := a.newTabWriter()
		fmt.Fprintln(tw, "TIME\tISSUE\tDEVICE\tSESSION\tNOTE")
		for _, fb := range data.Feedback.Recent {
			dev := firstNonEmpty(fb.DeviceName, fb.ModelName, fb.DeviceID, "-")
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n",
				fb.Ts.Format("2006-01-02 15:04:05"), fb.Code, dev, valueOrDash(fb.SessionID), valueOrDash(fb.Note))
		}
		_ = tw.Flush()
	}
	return nil
}

func (a *App) runTelemetryTrace(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota telemetry trace (--session <id> | --device <id> | --udid <udid>) [--limit <n>]")
		return nil
	}
	fs := flag.NewFlagSet("telemetry trace", flag.ContinueOnError)
	sessionID := fs.String("session", "", "")
	deviceID := fs.String("device", "", "")
	udid := fs.String("udid", "", "")
	limit := fs.Int("limit", 200, "")
	if _, err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}
	if strings.TrimSpace(*sessionID) == "" && strings.TrimSpace(*deviceID) == "" && strings.TrimSpace(*udid) == "" {
		return &UsageError{Code: "INVALID_ARGS", Message: "provide --session, --device, or --udid"}
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	data, err := c.TelemetryTrace(ctx, client.TelemetryTraceOptions{
		SessionID: strings.TrimSpace(*sessionID),
		DeviceID:  strings.TrimSpace(*deviceID),
		UDID:      strings.TrimSpace(*udid),
		Limit:     *limit,
	})
	if err != nil {
		return err
	}
	if a.Global.JSON {
		a.writeJSON(data)
		return nil
	}
	if data.Device != nil {
		fmt.Fprintf(a.Stdout, "Device: %s (%s)  Model: %s  OS: %s  Apple: %v\n",
			valueOrDash(data.Device.DeviceName), data.Device.ID, valueOrDash(data.Device.Model), valueOrDash(data.Device.OSVersion), data.Device.AppleRegistered)
	}
	if len(data.LinkedSessions) > 0 {
		fmt.Fprintf(a.Stdout, "Sessions: %s\n", strings.Join(data.LinkedSessions, ", "))
	}
	fmt.Fprintf(a.Stdout, "Events: %d  Span: %s  Retries: %d", data.Total, formatTelemetryDurationMs(data.TotalDurationMs), data.RetryCount)
	if len(data.FeedbackCodes) > 0 {
		fmt.Fprintf(a.Stdout, "  Feedback: %s", strings.Join(data.FeedbackCodes, ", "))
	}
	fmt.Fprintln(a.Stdout)
	if len(data.Events) == 0 {
		fmt.Fprintln(a.Stdout, "\nNo events found for this trace.")
		return nil
	}
	fmt.Fprintln(a.Stdout)
	tw := a.newTabWriter()
	fmt.Fprintln(tw, "TIME\t+DELTA\tEVENT\tSTATUS\tCODE\tDUR\tDETAIL")
	var prev time.Time
	for i, ev := range data.Events {
		delta := "-"
		if i > 0 {
			delta = "+" + formatTelemetryDurationMs(ev.Ts.Sub(prev).Milliseconds())
		}
		prev = ev.Ts
		detail := summarizeTraceExtra(ev.Extra, ev.ReleaseLabel)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			ev.Ts.Format("2006-01-02 15:04:05"), delta, ev.Type,
			valueOrDash(ev.Status), valueOrDash(ev.ErrorCode),
			formatTelemetryDurationMs(ev.DurationMs), valueOrDash(detail))
	}
	return tw.Flush()
}

func summarizeTraceExtra(raw, releaseLabel string) string {
	var parts []string
	if releaseLabel != "" {
		parts = append(parts, releaseLabel)
	}
	raw = strings.TrimSpace(raw)
	if raw != "" && raw[0] == '{' {
		var m map[string]any
		if json.Unmarshal([]byte(raw), &m) == nil {
			for _, k := range []string{"note", "error", "channel", "reason", "phase", "mode", "model"} {
				if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
					parts = append(parts, k+"="+strings.TrimSpace(v))
				}
			}
		}
	} else if raw != "" {
		parts = append(parts, raw)
	}
	return strings.Join(parts, " ")
}
