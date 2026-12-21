package server

import (
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	"monstrobook/internal/webui"
)

// clientProxyHandler forwards unmatched UI requests to an upstream web client
// server (such as the v3 Next.js React client running on localhost). When
// staticDir points at Next.js's .next/static directory, immutable hashed assets
// under /_next/static/ are served directly by Go to avoid unnecessary proxy hops
// and keep static traffic off the Node.js event loop.
func clientProxyHandler(targetURL, basePath, staticDir string) http.Handler {
	target, err := url.Parse(targetURL)
	if err != nil || target.Host == "" {
		return http.NotFoundHandler()
	}
	base := strings.TrimRight(basePath, "/")
	proxy := &httputil.ReverseProxy{
		Transport: &http.Transport{
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true,
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			origProto := pr.In.Header.Get("X-Forwarded-Proto")
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			if pr.In.TLS == nil && origProto != "" {
				pr.Out.Header.Set("X-Forwarded-Proto", origProto)
			}
			if base != "" {
				p := pr.Out.URL.Path
				if p == "/" {
					p = ""
				}
				pr.Out.URL.Path = base + p
				pr.Out.URL.RawPath = ""
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("web client proxy error", "path", r.URL.Path, "error", err)
			http.Error(w, http.StatusText(http.StatusBadGateway), http.StatusBadGateway)
		},
	}
	if staticDir == "" {
		return proxy
	}
	staticFS := os.DirFS(staticDir)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasPrefix(r.URL.Path, "/_next/static/") {
			rel := strings.TrimPrefix(path.Clean(r.URL.Path), "/_next/static/")
			if rel != "" && rel != "." && !strings.HasPrefix(rel, "..") && serveImmutableAsset(w, r, staticFS, rel) {
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

func serveImmutableAsset(w http.ResponseWriter, r *http.Request, files fs.FS, name string) bool {
	file, err := files.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	content, seekable := file.(io.ReadSeeker)
	if err != nil || !info.Mode().IsRegular() || !seekable {
		return false
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, info.Name(), info.ModTime(), content)
	return true
}

// clientHandler serves the web client from root when that directory exists on
// disk, falling back to the embedded web UI (when built with -tags embedui).
// The client is a Nuxt SPA (ssr false, target static) whose router renders its
// own 404 page, so any GET that is not a file and does not look like an asset
// (no extension) gets index.html. A missing asset is a plain 404. Directories
// are never listed.
func clientHandler(root, routerBase string) http.Handler {
	var files fs.FS
	if root != "" {
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			files = os.DirFS(root)
		}
	}
	if files == nil {
		files = webui.FS
	}
	return clientHandlerFS(files, routerBase)
}

func clientHandlerFS(files fs.FS, routerBase string) http.Handler {
	if files == nil {
		return http.NotFoundHandler()
	}
	base := strings.TrimRight(routerBase, "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if target, ok := legacyVueFeedTarget(name); ok {
			location := target
			if base != "" && strings.HasPrefix(r.RequestURI, base+"/") {
				location = base + target
			}
			if r.URL.RawQuery != "" {
				location += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, location, http.StatusFound)
			return
		}
		if name == "" {
			name = "index.html"
		}
		switch {
		case serveFile(w, r, files, name):
		case path.Ext(name) == "":
			if !serveFile(w, r, files, "index.html") {
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	})
}

// legacyVueFeedTarget maps v3 RSS siteURL paths (/library/<lib>/item/<id> and
// /library/<lib>/collection/<id>) to the routes the v2.39.0 Vue client handles.
func legacyVueFeedTarget(cleaned string) (string, bool) {
	parts := strings.Split(cleaned, "/")
	if len(parts) == 4 && parts[0] == "library" && parts[1] != "" && (parts[2] == "item" || parts[2] == "collection") && parts[3] != "" {
		return "/" + parts[2] + "/" + url.PathEscape(parts[3]), true
	}
	return "", false
}

// serveFile serves name when it is a regular file and reports whether it did.
func serveFile(w http.ResponseWriter, r *http.Request, files fs.FS, name string) bool {
	file, err := files.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	content, seekable := file.(io.ReadSeeker)
	if err != nil || !info.Mode().IsRegular() || !seekable {
		return false
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), content)
	return true
}
