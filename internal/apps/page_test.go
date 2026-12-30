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
	for _, fragment := range []string{"shot &amp; photo.png", `src="./shot%20&amp;%20photo.png"`, `<video src="./clip.webm" controls>`, `href="./mock.html"`, `href="./report.md"`, `href="./interactive/index.html"`} {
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
				if !strings.Contains(gallery, `href="./`+name+`"`) {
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

func TestPreparePageNamesDirectoriesByTheirRealName(t *testing.T) {
	const page = `<p>site</p>`
	root := t.TempDir()
	site := filepath.Join(root, "site")
	pageFile(t, site, "index.html", page)
	pageFile(t, site, "inner/deep/note.txt", "note")
	pageFile(t, root, "other/site/index.html", page)
	pageFile(t, root, "shot.png", "image")
	pageFile(t, root, "script.html", `<script>show(...items)</script>`)
	for _, test := range []struct {
		name    string
		from    string
		sources []string
		want    []string
	}{
		{"current directory", "site", []string{".", "../shot.png"}, []string{"site", "shot.png"}},
		{"parent directory", "site/inner", []string{"..", "../../shot.png"}, []string{"site", "shot.png"}},
		{"ancestor directory", "site/inner/deep", []string{"../..", "../../../shot.png"}, []string{"site", "shot.png"}},
		{"trailing slash", "", []string{"site/", "shot.png"}, []string{"site", "shot.png"}},
		{"equal names", "", []string{"site", "other/site/"}, []string{"0-site", "1-site"}},
		{"page that contains two dots", "site/inner", []string{"../../script.html", ".."}, []string{"script.html", "site"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			staging := t.TempDir()
			t.Setenv("TMPDIR", staging)
			t.Chdir(filepath.Join(root, test.from))
			directory := preparedPage(t, test.sources...)
			beside, err := os.ReadDir(staging)
			if err != nil {
				t.Fatal(err)
			}
			if len(beside) != 1 || beside[0].Name() != filepath.Base(directory) {
				t.Fatalf("files left beside the staging directory: %v", beside)
			}
			staged, err := os.ReadDir(directory)
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, 0, len(staged))
			for _, entry := range staged {
				names = append(names, entry.Name())
			}
			want := append(slices.Clone(test.want), "index.html")
			slices.Sort(want)
			if !slices.Equal(names, want) {
				t.Fatalf("staged %v, want %v", names, want)
			}
			gallery := pageContent(t, directory, "index.html")
			for _, name := range test.want {
				if !strings.Contains(gallery, `="./`+name) {
					t.Fatalf("gallery does not link %s: %s", name, gallery)
				}
				if strings.HasSuffix(name, "site") && pageContent(t, directory, name+"/index.html") != page {
					t.Fatalf("%s lost its page", name)
				}
			}
		})
	}
	if _, err := PreparePage(context.Background(), []string{"/", filepath.Join(root, "shot.png")}, 0); err == nil || !strings.Contains(err.Error(), "has no name") {
		t.Fatalf("root directory: %v", err)
	}
}

// linkedDirectory enters real/site through links/current. The files beside the
// link have the names of the files beside the directory, but other contents.
func linkedDirectory(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	pageFile(t, root, "real/site/index.html", "site")
	pageFile(t, root, "real/index.html", "real")
	pageFile(t, root, "real/shot.png", "real")
	pageFile(t, root, "real/only.png", "real")
	pageFile(t, root, "real/other/index.html", "real")
	for _, name := range []string{"index.html", "shot.png", "other/index.html"} {
		pageFile(t, root, "links/"+name, "beside the link")
	}
	current := filepath.Join(root, "links", "current")
	if err := os.Symlink(filepath.Join(root, "real", "site"), current); err != nil {
		t.Fatal(err)
	}
	t.Chdir(current)
}

func TestPreparePageFromLinkedDirectory(t *testing.T) {
	for _, test := range []struct {
		name    string
		sources []string
		want    map[string]string
	}{
		{"file beside the directory", []string{"../shot.png", "../only.png"}, map[string]string{"shot.png": "real", "only.png": "real"}},
		{"current directory", []string{".", "../shot.png"}, map[string]string{"site/index.html": "site", "shot.png": "real"}},
		{"parent directory", []string{"..", "../shot.png"}, map[string]string{"real/index.html": "real", "real/site/index.html": "site", "shot.png": "real"}},
		{"directory beside the directory", []string{"../other", "../shot.png"}, map[string]string{"other/index.html": "real", "shot.png": "real"}},
		{"single page", []string{"../index.html"}, map[string]string{"index.html": "real"}},
		{"file beside a link's target", []string{"../../links/current/../shot.png", "../only.png"}, map[string]string{"shot.png": "real", "only.png": "real"}},
		{"parent of a link's target", []string{"../../links/current/..", "../only.png"}, map[string]string{"real/index.html": "real", "real/site/index.html": "site", "only.png": "real"}},
		{"directory beside a link's target", []string{"../../links/current/../other", "../only.png"}, map[string]string{"other/index.html": "real", "only.png": "real"}},
		{"single page beside a link's target", []string{"../../links/current/../index.html"}, map[string]string{"index.html": "real"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			linkedDirectory(t)
			directory := preparedPage(t, test.sources...)
			for name, content := range test.want {
				if got := pageContent(t, directory, name); got != content {
					t.Fatalf("%s = %q, want %q", name, got, content)
				}
			}
		})
	}
}

func TestPreparePageGalleryLinksNamesWithColons(t *testing.T) {
	root := t.TempDir()
	image := pageFile(t, root, `shot-14:05 "a&b".png`, "image")
	page := pageFile(t, root, "note:1.html", "<p>note</p>")
	directory := preparedPage(t, image, page)
	gallery := pageContent(t, directory, "index.html")
	for _, link := range []string{`src="./shot-14:05%20%22a&amp;b%22.png"`, `href="./note:1.html"`} {
		if !strings.Contains(gallery, link) {
			t.Fatalf("gallery does not contain %s: %s", link, gallery)
		}
	}
}

func TestPreparePageGalleryDoesNotApplyHeaderRules(t *testing.T) {
	root := t.TempDir()
	rules := pageFile(t, root, "_headers", "/*\n  X-Test: yes\n")
	image := pageFile(t, root, "shot.png", "image")
	directory := preparedPage(t, rules, image)
	if _, err := os.Lstat(filepath.Join(directory, headersFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gallery kept a header rules file: %v", err)
	}
	if pageContent(t, directory, "0-_headers") != "/*\n  X-Test: yes\n" || !strings.Contains(pageContent(t, directory, "index.html"), `href="./0-_headers"`) {
		t.Fatal("selected file is missing from the gallery")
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
		if pageContent(t, directory, name) != content || !strings.Contains(gallery, `src="./`+name+`"`) {
			t.Fatalf("%s is missing or holds another file", name)
		}
	}
}

// As in the shell, a slash follows a link to a directory and refuses a file.
func TestPreparePageReadsTrailingSlashLikeTheShell(t *testing.T) {
	linkedDirectory(t)
	directory := preparedPage(t, "../../links/current/", "../shot.png")
	if got := pageContent(t, directory, "site/index.html"); got != "site" {
		t.Fatalf("site/index.html = %q, want the page the link leads to", got)
	}
	for _, source := range []string{"../../links/current", "../shot.png/"} {
		if directory, err := PreparePage(t.Context(), []string{source, "../only.png"}, 0); err == nil {
			_ = os.RemoveAll(directory)
			t.Errorf("accepted %s", source)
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
