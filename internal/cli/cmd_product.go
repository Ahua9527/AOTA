package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"

	"github.com/Ahua9527/AOTA/internal/client"
	"github.com/Ahua9527/AOTA/internal/issuereport"
)

func (a *App) confirmDelete(args []string, name, usage string, del func(*client.Client, string) error) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet(name+" delete", flag.ContinueOnError)
	yes, force := fs.Bool("yes", false, ""), fs.Bool("force", false, "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	if !*yes && !*force {
		return &UsageError{Code: "CONFIRMATION_REQUIRED", Message: "destructive action requires --yes flag"}
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	if err := del(c, pos[0]); err != nil {
		return err
	}
	return a.emit(map[string]any{"deleted": pos[0]}, "Deleted %s %s\n", name, pos[0])
}

func productPageURL(serverURL string, p client.ProductSummary) string {
	key := firstNonEmpty(p.Slug, p.ID)
	if serverURL == "" || key == "" {
		return ""
	}
	return strings.TrimRight(serverURL, "/") + "/products/" + key
}

func releasePageURL(serverURL string, p client.ProductSummary, releaseID string) string {
	page := productPageURL(serverURL, p)
	if page == "" || releaseID == "" {
		return ""
	}
	return page + "?r=" + releaseID
}

func pageURLFromReleaseURL(releaseURL string) string {
	if i := strings.IndexByte(releaseURL, '?'); i >= 0 {
		return releaseURL[:i]
	}
	return releaseURL
}

func (a *App) runProduct(ctx context.Context, args []string) error {
	return a.dispatch(args, "product", "aota product <list|get|create|update|icon|publish|unpublish|delete> [flags]", map[string]func([]string) error{
		"list":      func(r []string) error { return a.runProductList(ctx, r) },
		"ls":        func(r []string) error { return a.runProductList(ctx, r) },
		"get":       func(r []string) error { return a.runProductGet(ctx, r) },
		"show":      func(r []string) error { return a.runProductGet(ctx, r) },
		"inspect":   func(r []string) error { return a.runProductGet(ctx, r) },
		"create":    func(r []string) error { return a.runProductCreate(ctx, r) },
		"update":    func(r []string) error { return a.runProductUpdate(ctx, r) },
		"icon":      func(r []string) error { return a.runProductIcon(ctx, r) },
		"publish":   func(r []string) error { return a.runProductSetPublished(ctx, r, true) },
		"unpublish": func(r []string) error { return a.runProductSetPublished(ctx, r, false) },
		"delete": func(r []string) error {
			return a.confirmDelete(r, "product", "aota product delete <id|slug> --yes", func(c *client.Client, id string) error { return c.DeleteProduct(ctx, id) })
		},
		"rm": func(r []string) error {
			return a.confirmDelete(r, "product", "aota product delete <id|slug> --yes", func(c *client.Client, id string) error { return c.DeleteProduct(ctx, id) })
		},
	})
}

func (a *App) runProductList(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota product list [--q <q>] [--published all|true|false] [--limit <n>] [--offset <n>]")
		return nil
	}
	fs := flag.NewFlagSet("product list", flag.ContinueOnError)
	query, published, limit, offset := fs.String("q", "", ""), fs.String("published", "all", ""), fs.Int("limit", 200, ""), fs.Int("offset", 0, "")
	if _, err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}
	c, res, err := a.newClient(true)
	if err != nil {
		return err
	}
	data, err := c.ListProducts(ctx, client.ListProductsOptions{Query: *query, Published: *published, Limit: *limit, Offset: *offset})
	if err != nil {
		return err
	}
	rows := make([][]any, 0, len(data.Items))
	for i := range data.Items {
		data.Items[i].PageURL = productPageURL(res.Server, data.Items[i])
		p := data.Items[i]
		latest := valueOrDash(p.LatestVersion)
		if p.LatestVersion != "" && p.LatestBuild > 0 {
			latest = fmt.Sprintf("%s (%d)", p.LatestVersion, p.LatestBuild)
		}
		rows = append(rows, []any{p.ID, p.Slug, p.Name, p.Published, valueOrDash(strings.Join(p.Platforms, ",")), latest, p.Downloads, valueOrDash(p.PageURL)})
	}
	return a.emitTable(data, "No products found.", "ID\tSLUG\tNAME\tPUBLISHED\tPLATFORMS\tLATEST\tDOWNLOADS\tPAGE URL", rows, "%s\t%s\t%s\t%v\t%s\t%s\t%d\t%s")
}

func (a *App) runProductGet(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota product get <id|slug>")
		return nil
	}
	pos, err := parseFlagsInterspersed(flag.NewFlagSet("product get", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: aota product get <id|slug>"}
	}
	c, res, err := a.newClient(true)
	if err != nil {
		return err
	}
	detail, err := c.GetProduct(ctx, pos[0])
	if err != nil {
		return err
	}
	pageURL := productPageURL(res.Server, detail.Product)
	detail.Product.PageURL = pageURL
	for i := range detail.Variants {
		for j := range detail.Variants[i].Releases {
			detail.Variants[i].Releases[j].ReleaseURL = releasePageURL(res.Server, detail.Product, detail.Variants[i].Releases[j].ID)
		}
	}
	if a.Global.JSON {
		a.writeJSON(map[string]any{"product": detail.Product, "variants": detail.Variants, "page_url": pageURL})
		return nil
	}
	p := detail.Product
	fmt.Fprintf(a.Stdout, "%s (%s)\nID:        %s\nPublished: %v\nPage URL:  %s\n", p.Name, p.Slug, p.ID, p.Published, pageURL)
	if p.Description != "" {
		fmt.Fprintf(a.Stdout, "Desc:      %s\n", p.Description)
	}
	fmt.Fprintf(a.Stdout, "\nVariants (%d):\n", len(detail.Variants))
	rows := make([][]any, 0, len(detail.Variants))
	for _, v := range detail.Variants {
		latest, latestURL := "-", "-"
		if len(v.Releases) > 0 {
			latest = fmt.Sprintf("%s (%d) [%s]", valueOrDash(v.Releases[0].Version), v.Releases[0].Build, v.Releases[0].ID)
			latestURL = valueOrDash(v.Releases[0].ReleaseURL)
		}
		rows = append(rows, []any{v.ID, v.Platform, valueOrDash(v.Arch), valueOrDash(v.InstallerType), len(v.Releases), latest, latestURL})
	}
	return a.emitTable(nil, "  (none)", "VARIANT ID\tPLATFORM\tARCH\tTYPE\tRELEASES\tLATEST\tRELEASE URL", rows, "%s\t%s\t%s\t%s\t%d\t%s\t%s")
}

func (a *App) runProductCreate(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota product create --name <name> [--slug <slug>] [--description <text>] [--published] [--if-not-exists]")
		return nil
	}
	fs := flag.NewFlagSet("product create", flag.ContinueOnError)
	name, slug, ifNotExists := fs.String("name", "", ""), fs.String("slug", "", ""), fs.Bool("if-not-exists", false, "")
	var desc optionalStringFlag
	var published optionalBoolFlag
	fs.Var(&desc, "description", "")
	fs.Var(&published, "published", "")
	if _, err := parseFlagsInterspersed(fs, args); err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" {
		return &UsageError{Code: "MISSING_NAME", Message: "--name is required"}
	}
	a.beginIssueWatch(issuereport.OperationProductCreate)
	a.noteIssueContext("product_slug", strings.TrimSpace(*slug))
	c, res, err := a.newClient(true)
	if err != nil {
		return err
	}
	if *ifNotExists && strings.TrimSpace(*slug) != "" {
		if ex, err := c.GetProduct(ctx, strings.TrimSpace(*slug)); err == nil {
			u := productPageURL(res.Server, ex.Product)
			return a.emit(map[string]any{"created": false, "product": ex.Product, "page_url": u}, "Product already exists: %s (%s) — %s\n", ex.Product.ID, ex.Product.Slug, u)
		}
	}
	pub := published.set && published.value
	in := client.ProductCreateInput{Name: strings.TrimSpace(*name), Slug: strings.TrimSpace(*slug), Published: &pub}
	if desc.set {
		in.Description = &desc.value
	}
	p, err := c.CreateProduct(ctx, in)
	if err != nil {
		return err
	}
	u := productPageURL(res.Server, *p)
	return a.emit(map[string]any{"created": true, "product": p, "page_url": u}, "Created product %s (%s)\nPage URL: %s\n", p.ID, p.Slug, u)
}

func (a *App) runProductUpdate(ctx context.Context, args []string) error {
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: aota product update <id|slug> [--name <n>] [--slug <s>] [--description <d>] [--published=<bool>]")
		return nil
	}
	fs := flag.NewFlagSet("product update", flag.ContinueOnError)
	name, slug := fs.String("name", "", ""), fs.String("slug", "", "")
	var desc optionalStringFlag
	var published optionalBoolFlag
	fs.Var(&desc, "description", "")
	fs.Var(&published, "published", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: aota product update <id|slug> [flags]"}
	}
	in := client.ProductUpdateInput{Name: strings.TrimSpace(*name), Slug: strings.TrimSpace(*slug)}
	if desc.set {
		in.Description = &desc.value
	}
	if published.set {
		in.Published = &published.value
	}
	if in.Name == "" && in.Slug == "" && in.Description == nil && in.Published == nil {
		return &UsageError{Code: "NO_UPDATES", Message: "specify at least one field to update (--name, --slug, --description, --published)"}
	}
	if published.set && published.value {
		a.beginIssueWatch(issuereport.OperationPublish)
		a.noteIssueContext("product", pos[0])
	}
	c, res, err := a.newClient(true)
	if err != nil {
		return err
	}
	p, err := c.UpdateProduct(ctx, pos[0], in)
	if err != nil {
		return err
	}
	return a.emit(map[string]any{"product": p, "page_url": productPageURL(res.Server, *p)}, "Updated product %s (%s) — published=%v\n", p.ID, p.Slug, p.Published)
}

func (a *App) runProductSetPublished(ctx context.Context, args []string, published bool) error {
	verb := "publish"
	if !published {
		verb = "unpublish"
	}
	if a.Global.Help {
		fmt.Fprintf(a.Stdout, "Usage: aota product %s <id|slug>\n", verb)
		return nil
	}
	pos, err := parseFlagsInterspersed(flag.NewFlagSet("product "+verb, flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: fmt.Sprintf("usage: aota product %s <id|slug>", verb)}
	}
	if published {
		a.beginIssueWatch(issuereport.OperationPublish)
		a.noteIssueContext("product", pos[0])
	}
	c, res, err := a.newClient(true)
	if err != nil {
		return err
	}
	p, err := c.UpdateProduct(ctx, pos[0], client.ProductUpdateInput{Published: &published})
	if err != nil {
		return err
	}
	u := productPageURL(res.Server, *p)
	return a.emit(map[string]any{"product": p, "page_url": u}, "Product %s (%s) published=%v\nPage URL: %s\n", p.ID, p.Slug, p.Published, u)
}

func (a *App) runProductIcon(ctx context.Context, args []string) error {
	const usage = "aota product icon <id|slug> (--file <image-path> | --refresh [--release <id>] [--variant <id>])"
	if a.Global.Help {
		fmt.Fprintln(a.Stdout, "Usage: "+usage)
		return nil
	}
	fs := flag.NewFlagSet("product icon", flag.ContinueOnError)
	filePath := fs.String("file", "", "")
	refresh := fs.Bool("refresh", false, "")
	releaseID := fs.String("release", "", "")
	variantID := fs.String("variant", "", "")
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return &UsageError{Code: "INVALID_ARGS", Message: "usage: " + usage}
	}
	fp := strings.TrimSpace(*filePath)
	if (fp == "" && !*refresh) || (fp != "" && *refresh) {
		return &UsageError{Code: "INVALID_ARGS", Message: "specify either --file <image-path> or --refresh"}
	}
	c, _, err := a.newClient(true)
	if err != nil {
		return err
	}
	if fp != "" {
		res, err := c.UploadProductIcon(ctx, pos[0], fp)
		if err != nil {
			return err
		}
		return a.emit(res, "Updated custom icon for %s (%dx%d) -> %s\n", pos[0], res.Width, res.Height, res.IconURL)
	}
	res, err := c.RefreshProductIcon(ctx, pos[0], strings.TrimSpace(*releaseID), strings.TrimSpace(*variantID))
	if err != nil {
		return err
	}
	return a.emit(res, "Refreshed icon for %s from release %s (%s v%s build %d, %dx%d) -> %s\n",
		pos[0], res.ReleaseID, res.Platform, valueOrDash(res.Version), res.Build, res.Width, res.Height, res.IconURL)
}
