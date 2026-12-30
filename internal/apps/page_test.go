package apps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func pageFile(t *testing.T, root, name, content string) string {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func preparedPage(t *testing.T, files ...string) string {
	t.Helper()
	directory, err := PreparePage(context.Background(), files, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

func pageContent(t *testing.T, directory, name string) string {
	t.Helper()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPreparePageGalleryPreservesAssetsAndEscapesNames(t *testing.T) {
	root := t.TempDir()
	image := pageFile(t, root, "shot & photo.png", "image")
	video := pageFile(t, root, "clip.webm", "video")
	page := pageFile(t, root, "mock.html", "<p>mock</p>")
	report := pageFile(t, root, "report.md", "report")
	site := filepath.Join(root, "interactive")
	pageFile(t, site, "index.html", `<img src="image.png">`)
	pageFile(t, site, "image.png", "nested image")
	directory := preparedPage(t, image, video, page, report, site)
	content := pageContent(t, directory, "index.html")
	for _, fragment := range []string{"shot &amp; photo.png", `src="shot%20&amp;%20photo.png"`, `<video src="clip.webm" controls>`, `href="mock.html"`, `href="report.md"`, `href="interactive/index.html"`} {
		if !strings.Contains(content, fragment) {
			t.Fatalf("gallery missing %q: %s", fragment, content)
		}
	}
	if pageContent(t, directory, "interactive/image.png") != "nested image" || pageContent(t, directory, "shot & photo.png") != "image" {
		t.Fatal("asset contents changed")
	}
}

func TestPreparePageHTMLAndRelativeAssets(t *testing.T) {
	root := t.TempDir()
	html := `<link rel="stylesheet" href="style.css"><img src="image.png">`
	page := pageFile(t, root, "mock.html", html)
	style := pageFile(t, root, "style.css", "body{color:red}")
	image := pageFile(t, root, "image.png", "image")
	directory := preparedPage(t, page, style, image)
	if pageContent(t, directory, "index.html") != html || pageContent(t, directory, "style.css") != "body{color:red}" || pageContent(t, directory, "image.png") != "image" {
		t.Fatal("HTML site lost its page or relative assets")
	}
	single := preparedPage(t, page)
	if pageContent(t, single, "index.html") != html {
		t.Fatal("single HTML page changed")
	}
}

func TestPreparePageFollowsAssetsOfAssets(t *testing.T) {
	const page = `<link rel="stylesheet" href="style.css"><script type="module" src="app.js"></script>`
	files := map[string]string{
		"style.css": "body{background:url(bg.png)}",
		"bg.png":    "background",
		"app.js":    `import "./part.mjs"`,
		"part.mjs":  "export {}",
	}
	root := t.TempDir()
	sources := []string{pageFile(t, root, "bg.png", files["bg.png"]), pageFile(t, root, "mock.html", page)}
	for _, name := range []string{"style.css", "app.js", "part.mjs"} {
		sources = append(sources, pageFile(t, root, name, files[name]))
	}
	directory := preparedPage(t, sources...)
	if content := pageContent(t, directory, "index.html"); content != page {
		t.Fatalf("index is not the selected page: %s", content)
	}
	for name, content := range files {
		if pageContent(t, directory, name) != content {
			t.Fatalf("%s changed", name)
		}
	}
}

func TestPreparePageRecognizesEncodedAssetNames(t *testing.T) {
	for _, test := range []struct{ name, reference string }{
		{"Screen Shot (1).png", "Screen%20Shot%20(1).png"},
		{"red & blue.png", "red &amp; blue.png"},
		{"red & green.png", "red%20&amp;%20green.png"},
		{"größe.png", "gr%C3%B6%C3%9Fe.png"},
		{"50% off.png", "50%25%20off.png"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			html := `<style>img{width:100%}</style><img src="` + test.reference + `">`
			page := pageFile(t, root, "mock.html", html)
			image := pageFile(t, root, test.name, "image")
			directory := preparedPage(t, page, image)
			if content := pageContent(t, directory, "index.html"); content != html {
				t.Fatalf("index is not the selected page: %s", content)
			}
			if pageContent(t, directory, test.name) != "image" {
				t.Fatal("asset changed")
			}
		})
	}
}

func TestPreparePageGalleryKeepsPagesWorking(t *testing.T) {
	const html = `<link rel="stylesheet" href="style.css">`
	root := t.TempDir()
	style := pageFile(t, root, "style.css", "body{color:red}")
	notes := pageFile(t, root, "notes.txt", "notes")
	mock := pageFile(t, root, "mock.html", html)
	other := pageFile(t, root, "other.html", html)
	index := pageFile(t, root, "index.html", html)
	for _, test := range []struct {
		name  string
		pages []string
		want  []string
	}{
		{"unused extra file", []string{mock}, []string{"mock.html"}},
		{"two pages", []string{mock, other}, []string{"mock.html", "other.html"}},
		{"page named like the gallery", []string{index}, []string{"0-index.html"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := preparedPage(t, append(slices.Clone(test.pages), style, notes)...)
			gallery := pageContent(t, directory, "index.html")
			for _, name := range append(slices.Clone(test.want), "style.css", "notes.txt") {
				if !strings.Contains(gallery, `href="`+name+`"`) {
					t.Fatalf("gallery does not link %s: %s", name, gallery)
				}
			}
			for _, name := range test.want {
				if pageContent(t, directory, name) != html {
					t.Fatalf("%s changed", name)
				}
			}
			if pageContent(t, directory, "style.css") != "body{color:red}" {
				t.Fatal("stylesheet changed")
			}
		})
	}
}

func TestPreparePageDuplicateNamesRemainSeparate(t *testing.T) {
	root := t.TempDir()
	first := pageFile(t, root, "first/image.png", "first")
	second := pageFile(t, root, "second/image.png", "second")
	directory := preparedPage(t, first, second)
	if pageContent(t, directory, "0-image.png") != "first" || pageContent(t, directory, "1-image.png") != "second" {
		t.Fatal("duplicate names overwrote each other")
	}
	numbered := pageFile(t, root, "0-image.png", "numbered")
	directory = preparedPage(t, first, second, numbered)
	gallery := pageContent(t, directory, "index.html")
	for name, content := range map[string]string{"0-0-image.png": "first", "1-image.png": "second", "0-image.png": "numbered"} {
		if pageContent(t, directory, name) != content || !strings.Contains(gallery, `src="`+name+`"`) {
			t.Fatalf("%s is missing or holds another file", name)
		}
	}
}

func TestPreparePageRefusesUnsafeFilesAndCleansFailedStaging(t *testing.T) {
	root := t.TempDir()
	staging := t.TempDir()
	t.Setenv("TMPDIR", staging)
	t.Setenv("TMP", staging)
	t.Setenv("TEMP", staging)
	image := pageFile(t, root, "image.png", "image")
	link := filepath.Join(root, "link.png")
	if err := os.Symlink(image, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	site := filepath.Join(root, "site")
	pageFile(t, site, "index.html", "page")
	if err := os.Symlink(image, filepath.Join(site, "nested.png")); err != nil {
		t.Fatal(err)
	}
	for _, files := range [][]string{nil, {link}, {site}, {pageFile(t, root, ".env", "secret")}, {pageFile(t, root, "private.key", "secret")}, {filepath.Join(root, "missing")}} {
		if _, err := PreparePage(context.Background(), files, 0); err == nil {
			t.Fatalf("accepted unsafe selection: %v", files)
		}
	}
	entries, err := os.ReadDir(staging)
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed staging left files: %v %v", entries, err)
	}
}

func TestPreparePageUsesAppSourceExclusionsAndLimits(t *testing.T) {
	root := t.TempDir()
	pageFile(t, root, "index.html", "page")
	pageFile(t, root, ".env", "secret")
	pageFile(t, root, "node_modules/dependency.js", "generated")
	directory := preparedPage(t, root)
	if _, err := os.Stat(filepath.Join(directory, ".env")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("environment file copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "node_modules")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generated dependencies copied: %v", err)
	}
	large := pageFile(t, t.TempDir(), "large.png", "")
	if err := os.Truncate(large, MaxArchive+1); err != nil {
		t.Fatal(err)
	}
	if _, err := PreparePage(context.Background(), []string{large}, 0); !errors.Is(err, errSourceTooLarge) {
		t.Fatalf("oversized source accepted: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := PreparePage(ctx, []string{filepath.Join(root, "index.html")}, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled preparation accepted: %v", err)
	}
}
