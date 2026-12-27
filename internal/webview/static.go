package webview

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"
)

// All browser assets are embedded: opening the gallery never contacts a font,
// script or icon CDN. Only explicitly shipped files are exposed, not state files.
//
//go:embed static
var browserAssets embed.FS

// assets resolves the embedded tree once.
var assets = sync.OnceValue(func() fs.FS {
	tree, err := fs.Sub(browserAssets, "static")
	if err != nil {
		panic(err) // The embedded directory is checked at build time.
	}
	return tree
})

// indexHTML assembles the small shell with its functional HTML fragments.
// Partials are embedded but never exposed directly (allowedAssets excludes them).
var indexHTML = sync.OnceValue(func() []byte {
	raw, err := fs.ReadFile(assets(), "index.html")
	if err != nil {
		panic(err)
	}
	var out bytes.Buffer
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		const prefix = "<!-- include: "
		const suffix = " -->"
		if strings.HasPrefix(trimmed, prefix) && strings.HasSuffix(trimmed, suffix) {
			name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(trimmed, prefix), suffix))
			if !strings.HasPrefix(name, "partials/") || !strings.HasSuffix(name, ".html") || strings.Contains(name, "..") {
				panic("invalid HTML include: " + name)
			}
			fragment, err := fs.ReadFile(assets(), name)
			if err != nil {
				panic("missing HTML include " + name + ": " + err.Error())
			}
			out.Write(fragment)
			if !bytes.HasSuffix(fragment, []byte("\n")) {
				out.WriteByte('\n')
			}
			continue
		}
		out.WriteString(line)
	}
	return out.Bytes()
})

// Only touch files the page requests. Stream from embed.FS instead of copying
// each font into the Go heap before the first HTML response.
var assetTags sync.Map

// Reuse one read buffer per concurrent request instead of allocating a 32 KiB
// buffer for every asset hashed during the first page load.
var assetHashBuffers = sync.Pool{New: func() any {
	buffer := make([]byte, 32<<10)
	return &buffer
}}

func tagBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func assetTag(path string) string {
	if path == "/" {
		if tag, ok := assetTags.Load("/"); ok {
			return tag.(string)
		}
		tag := tagBytes(indexHTML())
		assetTags.Store("/", tag)
		return tag
	}
	if tag, ok := assetTags.Load(path); ok {
		return tag.(string)
	}
	file, err := assets().Open(path[1:])
	if err != nil {
		return ""
	}
	defer file.Close()
	hash := sha256.New()
	buffer := assetHashBuffers.Get().(*[]byte)
	_, err = io.CopyBuffer(hash, file, *buffer)
	assetHashBuffers.Put(buffer)
	if err != nil {
		return ""
	}
	tag := `"` + hex.EncodeToString(hash.Sum(nil)[:16]) + `"`
	assetTags.Store(path, tag)
	return tag
}

// allowedAssets is the explicit whitelist: only shipped browser files are ever
// exposed, never state files that happen to sit in the tree.
var allowedAssets = map[string]bool{
	"/":                                true,
	"/base.css":                        true,
	"/shell.css":                       true,
	"/controls.css":                    true,
	"/gallery.css":                     true,
	"/dialogs.css":                     true,
	"/repository.css":                  true,
	"/responsive.css":                  true,
	"/library.css":                     true,
	"/settings.css":                    true,
	"/core.js":                         true,
	"/settings-sections.js":            true,
	"/settings.js":                     true,
	"/ui.js":                           true,
	"/api.js":                          true,
	"/state.js":                        true,
	"/gallery.js":                      true,
	"/preview.js":                      true,
	"/upload.js":                       true,
	"/auth.js":                         true,
	"/repo.js":                         true,
	"/delivery.js":                     true,
	"/operations.js":                   true,
	"/events.js":                       true,
	"/bootstrap.js":                    true,
	"/favicon.png":                     true,
	"/favicon.svg":                     true,
	"/fonts/monaspace-xenon-var.woff2": true,
	"/fonts/lxgw-wenkai-regular.woff2": true,
	"/fonts/lxgw-wenkai-medium.woff2":  true,
	"/fonts/wordmark-quicksand.woff2":  true,
	"/fonts/Monaspace-OFL.txt":         true,
	"/fonts/LXGW-OFL.txt":              true,
	"/fonts/Quicksand-OFL.txt":         true,
}

// Additional JavaScript modules must be listed individually in allowedAssets.
func serveStatic(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if !allowedAssets[path] {
		http.NotFound(w, r)
		return
	}
	if tag := assetTag(path); tag != "" {
		w.Header().Set("ETag", tag)
		if strings.HasPrefix(path, "/fonts/") && strings.HasSuffix(path, ".woff2") {
			w.Header().Set("Cache-Control", "private, max-age=86400")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if matchesETag(r.Header.Get("If-None-Match"), tag) {
			w.Header().Del("Content-Length")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	// Set Content-Type ourselves: letting net/http infer it makes the first
	// request read the system mime.types catalog (several milliseconds).
	w.Header().Set("Content-Type", assetContentType(path))
	if path == "/" {
		http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(indexHTML()))
		return
	}
	file, err := assets().Open(path[1:])
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	seeker, ok := file.(io.ReadSeeker)
	if !ok {
		http.Error(w, "asset is not seekable", http.StatusInternalServerError)
		return
	}
	http.ServeContent(w, r, path, time.Time{}, seeker)
}

func assetContentType(path string) string {
	if path == "/" {
		return "text/html; charset=utf-8"
	}
	i := strings.LastIndexByte(path, '.')
	if i < 0 {
		return "application/octet-stream"
	}
	switch path[i+1:] {
	case "css":
		return "text/css; charset=utf-8"
	case "js":
		return "text/javascript; charset=utf-8"
	case "png":
		return "image/png"
	case "svg":
		return "image/svg+xml"
	case "woff2":
		return "font/woff2"
	case "txt":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// matchesETag implements the If-None-Match comparison for our exact tags,
// accepting the weak prefix and the "*" form.
func matchesETag(header, tag string) bool {
	if header == "" {
		return false
	}
	if strings.TrimSpace(header) == "*" {
		return true
	}
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == tag || strings.TrimPrefix(candidate, "W/") == tag {
			return true
		}
	}
	return false
}
