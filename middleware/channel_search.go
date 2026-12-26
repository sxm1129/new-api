package middleware

import (
	"net/http"
	"net/url"
	"strings"
)

// ChannelSearchQuery returns the structured parameters and whether the
// original query was valid. ParseQuery may also return partial results.
func ChannelSearchQuery(raw string) (url.Values, bool) {
	query, err := url.ParseQuery(raw)
	valid := err == nil
	for name := range query {
		if strings.EqualFold(name, "keyword") || strings.EqualFold(name, "filter") {
			delete(query, name)
			valid = false
		}
	}
	return query, valid
}

// ProtectChannelSearchURLs runs before Gin, whose automatic slash redirects
// would otherwise copy the original query into Location and the response body.
func ProtectChannelSearchURLs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			next.ServeHTTP(w, r)
			return
		}
		path := strings.TrimRight(r.URL.Path, "/")
		switch path {
		case "/channels", "/console/channel":
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				if query, valid := ChannelSearchQuery(r.URL.RawQuery); !valid {
					w.Header().Set("Cache-Control", "private, no-store")
					w.Header().Set("Referrer-Policy", "no-referrer")
					target := url.URL{Path: path, RawQuery: query.Encode()}
					http.Redirect(w, r, target.RequestURI(), http.StatusSeeOther)
					return
				}
			}
		case "/api/channel/search", "/api/channel/model-routing":
			if r.URL.Path == path+"/" && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
				// Route directly through the normal authentication and validation
				// chain. Never strip a search term and execute an unfiltered query.
				r.URL.Path, r.URL.RawPath = path, ""
				r.RequestURI = r.URL.RequestURI()
			}
		}
		next.ServeHTTP(w, r)
	})
}
