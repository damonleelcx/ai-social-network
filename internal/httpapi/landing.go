package httpapi

import (
	"bytes"
	"compress/gzip"
	"embed"
	"html"
	"io/fs"
	"net/http"
	"path"
	"strings"

	"github.com/damonleelcx/ai-social-network/internal/edition"
)

//go:embed landing
var landingFiles embed.FS

// Spelled out because the distroless image has no MIME database.
var landingTypes = map[string]string{
	".html":  "text/html; charset=utf-8",
	".css":   "text/css; charset=utf-8",
	".js":    "text/javascript; charset=utf-8",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".woff2": "font/woff2",
}

// landing serves the marketing site out of the binary. Text is gzipped once, up front:
// three.js alone is half a megabyte, and it's a page people open on their phones.
var landing = newLanding("", false)

// ICPFooter is the mainland China filing notice the home page must show when it is
// served from China: the ICP filing number, linked to the MIIT lookup, and the value-added
// telecom licence number. Empty values are left out; both empty means no notice.
func ICPFooter(beian, licence string) string {
	var parts []string
	if beian != "" {
		parts = append(parts, `<a href="https://beian.miit.gov.cn/" target="_blank" rel="noopener">`+html.EscapeString(beian)+`</a>`)
	}
	if licence != "" {
		parts = append(parts, "增值电信业务经营许可证："+html.EscapeString(licence))
	}
	if len(parts) == 0 {
		return ""
	}
	return `<p class="icp" lang="zh-CN">` + strings.Join(parts, " · ") + "</p>\n"
}

// newLanding builds the site. A non-empty footer is added inside the home page's footer.
// withChina also builds the China edition (landing_cn.go), served at / to a client that says it is
// the China edition (internal/edition), with its rewritten scripts under /landing/cn/.
func newLanding(footer string, withChina bool) http.Handler {
	global := buildLanding(footer, false)
	var china map[string]*staticAsset
	if withChina {
		china = buildLanding(footer, true)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, assets := r.URL.Path, global
		if rest, ok := strings.CutPrefix(name, "/landing/cn/"); ok && china != nil {
			name, assets = "/landing/"+rest, china
		}
		if name == "/" {
			name = "/landing/index.html"
			if china != nil {
				w.Header().Set("Vary", "X-Suki-Edition, User-Agent, Referer")
				if edition.FromRequest(r) == edition.China {
					assets = china
				}
			}
		}
		serveLanding(w, r, assets, name)
	})
}

func buildLanding(footer string, china bool) map[string]*staticAsset {
	assets := map[string]*staticAsset{}
	err := fs.WalkDir(landingFiles, "landing", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ctype, ok := landingTypes[path.Ext(name)]
		if !ok {
			return nil // licences and notes ship in the repo, not on the site
		}
		body, err := landingFiles.ReadFile(name)
		if err != nil {
			return err
		}
		if china {
			body = chinaLanding(name, body)
			if name == "landing/index.html" {
				// Its own scripts, which say it the China way.
				for _, js := range []string{"app.js", "i18n.js", "scene.js"} {
					body = bytes.ReplaceAll(body, []byte(`"/landing/`+js+`"`), []byte(`"/landing/cn/`+js+`"`))
				}
			}
		}
		if footer != "" && name == "landing/index.html" {
			body = bytes.Replace(body, []byte("</footer>"), []byte(footer+"</footer>"), 1)
		}
		a, err := newStaticAsset(body, ctype)
		if err != nil {
			return err
		}
		assets["/"+name] = a
		return nil
	})
	if err != nil {
		panic(err) // embedded at build time, so this can only be a bad build
	}
	return assets
}

func serveLanding(w http.ResponseWriter, r *http.Request, assets map[string]*staticAsset, name string) {
	a, ok := assets[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	// File names aren't hashed, and the page, its styles and its scripts have to change
	// together, so those revalidate every time. An unchanged file costs a 304.
	// Vendored code has its version in its name, so a new version is a new URL and the old
	// one never changes: browsers keep it, and a return visit skips half a megabyte.
	if strings.HasPrefix(name, "/landing/vendor/") {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else if strings.HasPrefix(a.ctype, "text/") {
		h.Set("Cache-Control", "no-cache")
	} else {
		h.Set("Cache-Control", "public, max-age=3600")
	}
	a.serve(w, r)
}

func gzipped(body []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if _, err := gz.Write(body); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
