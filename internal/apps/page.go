package apps

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const indexPage = "index.html"

type showSource struct {
	path string
	name string
	dir  bool
}

// showCopy writes through a root on the staging directory, so no selected name
// can place a file outside it.
type showCopy struct {
	staging *os.Root
	limit   SizeLimit
	bytes   int64
	files   int
}

// PreparePage stages selected files as a gallery or an HTML site for the normal app upload.
func PreparePage(ctx context.Context, files []string, limit SizeLimit) (directory string, err error) {
	sources, err := showSources(files)
	if err != nil {
		return "", err
	}
	directory, err = os.MkdirTemp("", "mesh-show-*")
	if err != nil {
		return "", fmt.Errorf("app: create staging directory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(directory)
		}
	}()
	err = writeShow(ctx, directory, sources, limit)
	return directory, err
}

func showSources(files []string) ([]showSource, error) {
	if len(files) == 0 {
		return nil, errors.New("app: choose at least one file or an HTML directory")
	}
	sources := make([]showSource, 0, len(files))
	for _, file := range files {
		source, err := inspectShowSource(file)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func inspectShowSource(file string) (showSource, error) {
	// The path stays as it was given: Clean, Join and Dir shorten link/.. as text,
	// which names another file than the one the shell reads.
	source := showSource{path: file}
	info, err := os.Lstat(source.path)
	if err != nil {
		return source, fmt.Errorf("app: read selected file: %w", err)
	}
	source.dir = info.IsDir()
	if !source.dir && !info.Mode().IsRegular() {
		return source, fmt.Errorf("app: select a regular file or HTML directory: %s", file)
	}
	named, err := realPath(source.path)
	if err != nil {
		return source, fmt.Errorf("app: name selected file: %w", err)
	}
	source.name = filepath.Base(named)
	if !filepath.IsLocal(source.name) {
		return source, fmt.Errorf("app: selected directory has no name: %s", file)
	}
	if excluded(source.name) || secretName(source.name) {
		return source, fmt.Errorf("app: environment, credential or generated source is excluded: %s", file)
	}
	if !source.dir {
		return source, nil
	}
	index, err := os.Lstat(source.path + string(filepath.Separator) + indexPage)
	if err != nil || !index.Mode().IsRegular() {
		return source, fmt.Errorf("app: directory must contain a regular index.html: %s", file)
	}
	return source, nil
}

func writeShow(ctx context.Context, directory string, sources []showSource, limit SizeLimit) error {
	staging, err := os.OpenRoot(directory)
	if err != nil {
		return fmt.Errorf("app: open staging directory: %w", err)
	}
	defer func() { _ = staging.Close() }()
	copier := &showCopy{staging: staging, limit: limit}
	if len(sources) == 1 && (sources[0].dir || showHTML(sources[0].name)) {
		destination := "."
		if !sources[0].dir {
			destination = indexPage
		}
		return copier.asset(ctx, sources[0], destination)
	}
	page, err := showPageWithAssets(sources, limit)
	if err != nil {
		return err
	}
	if page >= 0 {
		return copier.site(ctx, sources, page)
	}
	var sections strings.Builder
	names := galleryNames(sources)
	for i, source := range sources {
		asset := names[i]
		if err := copier.asset(ctx, source, asset); err != nil {
			return err
		}
		sections.WriteString(showSection(source, asset))
	}
	pageHTML := `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>` + html.EscapeString(sources[0].name) + `</title>
<style>:root{color-scheme:light dark}body{font:16px/1.55 system-ui,sans-serif;max-width:860px;margin:2rem auto;padding:0 1rem}img,video{max-width:100%}figure{margin:1.5rem 0}figcaption{font-size:.85rem}</style></head><body><main>` + sections.String() + `</main></body></html>`
	if err := staging.WriteFile(indexPage, []byte(pageHTML), 0600); err != nil {
		return fmt.Errorf("app: write gallery: %w", err)
	}
	return nil
}

// galleryNames keeps every name that is unique, so a page in the gallery still
// finds the files it was selected with. The gallery itself is index.html, a
// loose _headers must not set the app's header rules, and a staging directory can
// ignore case.
func galleryNames(sources []showSource) []string {
	uses := map[string]int{indexPage: 1, headersFile: 1}
	for _, source := range sources {
		uses[strings.ToLower(source.name)]++
	}
	names := make([]string, len(sources))
	for i, source := range sources {
		name := source.name
		if uses[strings.ToLower(name)] > 1 {
			name = numberedName(i, name, uses)
		}
		names[i] = name
	}
	return names
}

func numberedName(number int, name string, uses map[string]int) string {
	for {
		name = fmt.Sprintf("%d-%s", number, name)
		key := strings.ToLower(name)
		if uses[key] == 0 {
			uses[key] = 1
			return name
		}
	}
}

func showHTML(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".html" || ext == ".htm"
}

func showPageWithAssets(sources []showSource, limit SizeLimit) (int, error) {
	page := -1
	names := make(map[string]bool, len(sources))
	for i, source := range sources {
		if names[source.name] {
			return -1, nil
		}
		names[source.name] = true
		if source.dir || !showHTML(source.name) {
			continue
		}
		if page >= 0 {
			return -1, nil
		}
		page = i
	}
	if page < 0 {
		return -1, nil
	}
	complete, err := pageUsesAll(sources, page, limit)
	if err != nil || !complete {
		return -1, err
	}
	return page, nil
}

// pageUsesAll follows names from the page through the text assets it uses, such
// as a font named only by a stylesheet.
func pageUsesAll(sources []showSource, page int, limit SizeLimit) (bool, error) {
	used := map[int]bool{page: true}
	for pending := []int{page}; len(pending) > 0; pending = pending[1:] {
		content, err := readShowText(sources[pending[0]].path, limit)
		if err != nil {
			return false, err
		}
		for i, source := range sources {
			if used[i] || !content.mentions(source.name) {
				continue
			}
			used[i] = true
			if !source.dir && showText(source.name) {
				pending = append(pending, i)
			}
		}
	}
	return len(used) == len(sources), nil
}

func showText(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".css", ".js", ".mjs", ".json", ".webmanifest", ".svg":
		return true
	default:
		return false
	}
}

// assetText is a text file as written and with its HTML and URL escapes decoded.
type assetText struct{ raw, decoded string }

var urlEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

func newAssetText(content []byte) assetText {
	decoded := urlEscape.ReplaceAllStringFunc(html.UnescapeString(string(content)), func(escape string) string {
		value, err := url.PathUnescape(escape)
		if err != nil {
			return escape
		}
		return value
	})
	return assetText{raw: string(content), decoded: decoded}
}

func (t assetText) mentions(name string) bool {
	return strings.Contains(t.raw, name) || strings.Contains(t.decoded, name)
}

func readShowText(file string, limit SizeLimit) (assetText, error) {
	f, err := os.Open(file) //nolint:gosec // Read the explicitly selected text file; size is bounded before staging.
	if err != nil {
		return assetText{}, fmt.Errorf("app: open selected text file: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(limit.Reader(f))
	if err != nil {
		return assetText{}, fmt.Errorf("app: read selected text file: %w", err)
	}
	if limit.Exceeded(int64(len(data))) {
		return assetText{}, errSourceTooLarge
	}
	return newAssetText(data), nil
}

func (c *showCopy) site(ctx context.Context, sources []showSource, page int) error {
	for i, source := range sources {
		name := source.name
		if i == page {
			name = indexPage
		}
		if i != page && name == indexPage {
			return errors.New("app: an asset named index.html conflicts with the selected page")
		}
		if err := c.asset(ctx, source, name); err != nil {
			return err
		}
	}
	return nil
}

func showSection(source showSource, asset string) string {
	// Without ./ a name with a colon reads as a URL with a scheme.
	href := "./" + url.PathEscape(asset)
	if source.dir {
		href += "/index.html"
	}
	href, label := html.EscapeString(href), html.EscapeString(source.name)
	if source.dir || showHTML(source.name) {
		return `<p><a href="` + href + `">` + label + `</a></p>` + "\n"
	}
	switch strings.ToLower(filepath.Ext(source.name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".avif":
		return `<figure><img src="` + href + `" alt="` + label + `"><figcaption>` + label + `</figcaption></figure>` + "\n"
	case ".mp4", ".webm", ".mov":
		return `<figure><video src="` + href + `" controls></video><figcaption>` + label + `</figcaption></figure>` + "\n"
	default:
		return `<p><a href="` + href + `">` + label + `</a></p>` + "\n"
	}
}

func (c *showCopy) asset(ctx context.Context, source showSource, destination string) error {
	rootPath, name := source.path, "."
	if !source.dir {
		rootPath, name = filepath.Split(source.path)
	}
	if rootPath == "" {
		rootPath = "."
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("app: open source directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if !source.dir {
		return c.file(ctx, root, name, destination)
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		return c.entry(ctx, root, destination, name, entry, walkErr)
	})
	if err != nil {
		return fmt.Errorf("app: copy selected directory: %w", err)
	}
	return nil
}

func (c *showCopy) entry(ctx context.Context, root *os.Root, destination, name string, entry fs.DirEntry, walkErr error) error {
	if walkErr != nil {
		return walkErr
	}
	if excluded(name) && entry.IsDir() {
		return fs.SkipDir
	}
	if excluded(name) || entry.IsDir() {
		return nil
	}
	if secretName(name) || !entry.Type().IsRegular() {
		return fmt.Errorf("app: unsupported source file: %s", name)
	}
	return c.file(ctx, root, name, filepath.Join(destination, name))
}

func (c *showCopy) file(ctx context.Context, root *os.Root, name, destination string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("app: prepare selected file: %w", err)
	}
	f, err := root.Open(name)
	if err != nil {
		return fmt.Errorf("app: open source: %w", err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("app: inspect source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("app: source must be a regular file")
	}
	c.bytes += info.Size()
	c.files++
	if c.limit.Exceeded(c.bytes) || c.files > maxSourceFiles {
		return errSourceTooLarge
	}
	if err := c.staging.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return fmt.Errorf("app: create asset directory: %w", err)
	}
	out, err := c.staging.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("app: create asset: %w", err)
	}
	_, copyErr := io.CopyN(out, f, info.Size())
	return errors.Join(copyErr, out.Close())
}
