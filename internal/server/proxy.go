package server

import (
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"regexp"
	"time"

	define "github.com/soulteary/apt-proxy/define"
	rewriter "github.com/soulteary/apt-proxy/internal/rewriter"
	state "github.com/soulteary/apt-proxy/state"
)

var hostPatternMap = map[*regexp.Regexp][]define.Rule{
	define.UBUNTU_HOST_PATTERN:       define.UBUNTU_DEFAULT_CACHE_RULES,
	define.UBUNTU_PORTS_HOST_PATTERN: define.UBUNTU_PORTS_DEFAULT_CACHE_RULES,
	define.DEBIAN_HOST_PATTERN:       define.DEBIAN_DEFAULT_CACHE_RULES,
	define.CENTOS_HOST_PATTERN:       define.CENTOS_DEFAULT_CACHE_RULES,
	define.ALPINE_HOST_PATTERN:       define.ALPINE_DEFAULT_CACHE_RULES,
}

var (
	rewriters        *rewriter.URLRewriters
	defaultTransport = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 45 * time.Second,
		DisableKeepAlives:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    false,
	}
)

// PackageStruct is the main HTTP handler that routes requests to appropriate
// distribution-specific handlers and applies caching rules.
type PackageStruct struct {
	Handler  http.Handler  // The underlying HTTP handler (typically a reverse proxy)
	Rules    []define.Rule // Caching rules for different package types
	CacheDir string        // Cache directory path for statistics
}

// responseWriter wraps http.ResponseWriter to inject cache control headers
// based on the matched caching rule.
type responseWriter struct {
	http.ResponseWriter
	rule *define.Rule // The matched caching rule for this request
}

// CreatePackageStructRouter initializes and returns a new PackageStruct instance
// configured for the current proxy mode. It sets up URL rewriters and caching rules.
func CreatePackageStructRouter(cacheDir string) *PackageStruct {
	mode := state.GetProxyMode()
	rewriters = rewriter.CreateNewRewriters(mode)

	// Create the PackageStruct that will hold our handlers
	ps := &PackageStruct{
		Rules:    rewriter.GetRewriteRulesByMode(mode),
		CacheDir: cacheDir,
	}

	// Create the ReverseProxy with a Director that performs URL rewriting
	ps.Handler = &httputil.ReverseProxy{
		Director: func(r *http.Request) {
			// The Director is responsible for modifying the request before it's sent upstream
			// We need to perform URL rewriting here to set the proper scheme, host, and path
			
			// Find which distribution pattern matches this request
			path := r.URL.Path
			for pattern, rules := range hostPatternMap {
				if pattern.MatchString(path) {
					// Find the specific rule that matches
					rule, match := rewriter.MatchingRule(path, rules)
					if match && rule.Rewrite {
						// Perform the URL rewriting
						rewriter.RewriteRequestByMode(r, rewriters, rule.OS)
						
						if r.URL != nil && r.URL.Scheme != "" && r.URL.Host != "" {
							// Update the Host header to match the rewritten URL
							r.Host = r.URL.Host
						}
					}
					break // Only match one pattern
				}
			}
		},
		Transport: defaultTransport,
	}

	return ps
}

// CreateRouter creates an http.Handler with orthodox routing using http.ServeMux.
// It registers home and ping handlers, and uses the provided handler for package requests.
func CreateRouter(handler http.Handler, cacheDir string) http.Handler {
	// Use http.ServeMux for orthodox routing
	mux := http.NewServeMux()

	// Register ping endpoint handler first (most specific route)
	mux.HandleFunc("/_/ping/", func(rw http.ResponseWriter, r *http.Request) {
		handlePing(rw, r)
	})

	// Register home page handler for exact "/" path
	mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		// Only handle exact "/" path, delegate everything else to package proxy
		if r.URL.Path != "/" {
			handler.ServeHTTP(rw, r)
			return
		}
		handleHomePage(rw, r, cacheDir)
	})

	return mux
}

// handleHomePage serves the home page with statistics
func handleHomePage(rw http.ResponseWriter, r *http.Request, cacheDir string) {
	tpl, status := RenderInternalUrls("/", cacheDir)
	rw.WriteHeader(status)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := io.WriteString(rw, tpl); err != nil {
		log.Printf("Error rendering home page: %v", err)
	}
}

// handlePing serves the ping endpoint
func handlePing(rw http.ResponseWriter, r *http.Request) {
	rw.WriteHeader(http.StatusOK)
	rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if _, err := io.WriteString(rw, "pong"); err != nil {
		log.Printf("Error writing ping response: %v", err)
	}
}

// ServeHTTP implements http.Handler interface. It processes incoming requests,
// matches them against caching rules, and routes them to the appropriate handler.
// If a matching rule is found, the request is processed with cache control headers.
func (ap *PackageStruct) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	rule := ap.handleExternalURLs(r)
	if rule != nil {
		if ap.Handler != nil {
			ap.Handler.ServeHTTP(&responseWriter{rw, rule}, r)
		} else {
			http.Error(rw, "Internal Server Error: handler not initialized", http.StatusInternalServerError)
		}
	} else {
		http.NotFound(rw, r)
	}
}

// handleExternalURLs processes requests for external package repositories.
// It matches the request path against known distribution patterns and returns
// the appropriate caching rule if a match is found.
func (ap *PackageStruct) handleExternalURLs(r *http.Request) *define.Rule {
	path := r.URL.Path
	for pattern, rules := range hostPatternMap {
		if pattern.MatchString(path) {
			return ap.processMatchingRule(r, rules)
		}
	}
	return nil
}

// processMatchingRule processes a request that matches a distribution pattern.
// It finds the specific caching rule and removes client cache control headers.
// Note: URL rewriting is now handled in the Director function, not here.
func (ap *PackageStruct) processMatchingRule(r *http.Request, rules []define.Rule) *define.Rule {
	rule, match := rewriter.MatchingRule(r.URL.Path, rules)
	if !match {
		return nil
	}

	// Remove client cache control headers
	r.Header.Del("Cache-Control")
	
	// Note: We no longer call rewriteRequest here because URL rewriting
	// is now handled in the Director function of the ReverseProxy
	
	return rule
}

// WriteHeader implements http.ResponseWriter interface. It injects cache control
// headers based on the matched rule before writing the status code.
func (rw *responseWriter) WriteHeader(status int) {
	if rw.shouldSetCacheControl(status) {
		rw.Header().Set("Cache-Control", rw.rule.CacheControl)
	}
	rw.ResponseWriter.WriteHeader(status)
}

// shouldSetCacheControl determines whether cache control headers should be set
// for the given HTTP status code. Only certain status codes are cacheable.
func (rw *responseWriter) shouldSetCacheControl(status int) bool {
	return rw.rule != nil &&
		rw.rule.CacheControl != "" &&
		(status == http.StatusOK || status == http.StatusNotFound)
}
