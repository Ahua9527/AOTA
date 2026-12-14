package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Ahua9527/AOTA/internal/client"
)

func (a *App) runWebhook(ctx context.Context, args []string) error {
	return a.dispatch(args, "webhook", "aota webhook <get|set|test|delete> [<product> | --admin] [flags]", map[string]func([]string) error{
		"get":    func(r []string) error { return a.runWebhookGet(ctx, r) },
		"show":   func(r []string) error { return a.runWebhookGet(ctx, r) },
		"set":    func(r []string) error { return a.runWebhookSet(ctx, r) },
		"update": func(r []string) error { return a.runWebhookSet(ctx, r) },
		"test":   func(r []string) error { return a.runWebhookTest(ctx, r) },
		"delete": func(r []string) error { return a.runWebhookDelete(ctx, r) },
		"rm":     func(r []string) error { return a.runWebhookDelete(ctx, r) },
	})
}

func resolveWebhookTarget(pos []string, isAdmin bool, usage string) (string, error) {
	if isAdmin {
		if len(pos) > 0 {
			return "", &UsageError{Code: "INVALID_ARGS", Message: "cannot specify both a product and --admin; usage: " + usage}
		}
		return "", nil
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return "", &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	return strings.TrimSpace(pos[0]), nil
}

func webhookScopeLabel(product string, isAdmin bool) string {
	if isAdmin {
		return "admin"
	}
	return "product " + product
}

func (a *App) readWebhookValue(direct, fileFlag optionalStringFlag, name string) (string, error) {
	if direct.set && fileFlag.set {
		return "", &UsageError{Code: "CONFLICTING_FLAGS", Message: fmt.Sprintf("specify only one of --%s or --%s-file", name, name)}
	}
	if fileFlag.set {
		p := strings.TrimSpace(fileFlag.value)
		var b []byte
		var err error
		if p == "-" {
			b, err = io.ReadAll(a.Stdin)
		} else {
			b, err = os.ReadFile(p)
		}
		if err != nil {
			return "", &UsageError{Code: "FILE_READ_ERROR", Message: fmt.Sprintf("read --%s-file: %v", name, err)}
		}
		val := strings.TrimSpace(string(b))
		if val == "" {
			return "", &UsageError{Code: "EMPTY_VALUE", Message: fmt.Sprintf("--%s-file is empty", name)}
		}
		return val, nil
	}
	if direct.set {
		val := strings.TrimSpace(direct.value)
		if val == "" {
			return "", &UsageError{Code: "EMPTY_VALUE", Message: fmt.Sprintf("--%s must not be empty", name)}
		}
		return val, nil
	}
	return "", nil
}

func (a *App) runWebhookGet(ctx context.Context, args []string) error {
	usage := "aota webhook get [<product> | --admin]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("webhook get", flag.ContinueOnError)
	isAdmin := fs.Bool("admin", false, "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	product, err := resolveWebhookTarget(pos, *isAdmin, usage)
	if err != nil {
		return err
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	var cfg *client.WebhookConfig
	if *isAdmin {
		cfg, err = c.GetAdminWebhook(ctx)
	} else {
		cfg, err = c.GetProductWebhook(ctx, product)
	}
	if err != nil {
		return err
	}
	if a.Global.JSON {
		a.writeJSON(cfg)
		return nil
	}
	if !cfg.Configured {
		fmt.Fprintf(a.Stdout, "No %s webhook configured.\n", webhookScopeLabel(product, *isAdmin))
		return nil
	}
	tw := a.newTabWriter()
	fmt.Fprintf(tw, "Scope:\t%s\nConfigured:\t%v\nKind:\t%s\nHost:\t%s\nSecret Set:\t%v\n",
		webhookScopeLabel(product, *isAdmin), cfg.Configured, valueOrDash(cfg.Kind), valueOrDash(cfg.Host), cfg.SecretSet)
	_ = tw.Flush()
	return nil
}

func (a *App) runWebhookSet(ctx context.Context, args []string) error {
	usage := "aota webhook set [<product> | --admin] --kind <dingtalk|json> [--webhook-url <url> | --webhook-url-file <path|->] [--secret <sec> | --secret-file <path|->]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("webhook set", flag.ContinueOnError)
	isAdmin := fs.Bool("admin", false, "")
	var kind, rawURL, urlFile, secret, secretFile optionalStringFlag
	fs.Var(&kind, "kind", "")
	fs.Var(&rawURL, "webhook-url", "")
	fs.Var(&urlFile, "webhook-url-file", "")
	fs.Var(&secret, "secret", "")
	fs.Var(&secretFile, "secret-file", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	product, err := resolveWebhookTarget(pos, *isAdmin, usage)
	if err != nil {
		return err
	}
	if urlFile.set && secretFile.set && strings.TrimSpace(urlFile.value) == "-" && strings.TrimSpace(secretFile.value) == "-" {
		return &UsageError{Code: "CONFLICTING_FLAGS", Message: "cannot read both --webhook-url-file and --secret-file from stdin (-)"}
	}
	urlVal, err := a.readWebhookValue(rawURL, urlFile, "webhook-url")
	if err != nil {
		return err
	}
	secretVal, err := a.readWebhookValue(secret, secretFile, "secret")
	if err != nil {
		return err
	}
	if !kind.set && urlVal == "" && secretVal == "" {
		return &UsageError{Code: "NO_UPDATES", Message: "specify at least one of --kind, --webhook-url/--webhook-url-file, or --secret/--secret-file"}
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	k := strings.ToLower(strings.TrimSpace(kind.value))
	if k == "" {
		var cur *client.WebhookConfig
		if *isAdmin {
			cur, err = c.GetAdminWebhook(ctx)
		} else {
			cur, err = c.GetProductWebhook(ctx, product)
		}
		if err != nil {
			return err
		}
		if cur.Configured && cur.Kind != "" {
			k = cur.Kind
		} else {
			return &UsageError{Code: "MISSING_KIND", Message: "--kind is required (dingtalk or json)"}
		}
	}
	if k != "dingtalk" && k != "json" {
		return &UsageError{Code: "INVALID_KIND", Message: "kind must be dingtalk or json"}
	}
	in := client.WebhookInput{Kind: k, URL: urlVal, Secret: secretVal}
	var saved *client.WebhookConfig
	if *isAdmin {
		saved, err = c.SetAdminWebhook(ctx, in)
	} else {
		saved, err = c.SetProductWebhook(ctx, product, in)
	}
	if err != nil {
		return err
	}
	return a.emit(saved, "Saved %s webhook (kind=%s host=%s secret_set=%v)\n",
		webhookScopeLabel(product, *isAdmin), saved.Kind, valueOrDash(saved.Host), saved.SecretSet)
}

func (a *App) runWebhookTest(ctx context.Context, args []string) error {
	usage := "aota webhook test [<product> | --admin]"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("webhook test", flag.ContinueOnError)
	isAdmin := fs.Bool("admin", false, "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	product, err := resolveWebhookTarget(pos, *isAdmin, usage)
	if err != nil {
		return err
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	var res *client.WebhookTestResult
	if *isAdmin {
		res, err = c.TestAdminWebhook(ctx)
	} else {
		res, err = c.TestProductWebhook(ctx, product)
	}
	if err != nil {
		return err
	}
	return a.emit(res, "Test notification sent to %s webhook.\n", webhookScopeLabel(product, *isAdmin))
}

func (a *App) runWebhookDelete(ctx context.Context, args []string) error {
	usage := "aota webhook delete [<product> | --admin] --yes"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("webhook delete", flag.ContinueOnError)
	isAdmin := fs.Bool("admin", false, "")
	yes, force := fs.Bool("yes", false, ""), fs.Bool("force", false, "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	product, err := resolveWebhookTarget(pos, *isAdmin, usage)
	if err != nil {
		return err
	}
	if !*yes && !*force {
		return &UsageError{Code: "CONFIRMATION_REQUIRED", Message: "destructive action requires --yes flag"}
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	var res *client.WebhookConfig
	if *isAdmin {
		res, err = c.DeleteAdminWebhook(ctx)
	} else {
		res, err = c.DeleteProductWebhook(ctx, product)
	}
	if err != nil {
		return err
	}
	return a.emit(res, "Removed %s webhook.\n", webhookScopeLabel(product, *isAdmin))
}
