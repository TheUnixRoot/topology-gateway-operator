package oai

import (
	"net/http"
	"path"
	"strings"
)

// CleanPaths answers paths that are not in canonical form ("//", "/./", "/../") with a JSON 404. http.ServeMux would redirect
// them, and the body of its redirects is HTML.
func CleanPaths(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := path.Clean("/" + r.URL.Path)
		if clean != "/" && strings.HasSuffix(r.URL.Path, "/") {
			clean += "/"
		}
		if clean != r.URL.Path {
			WriteError(w, &Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "not_found", Message: "Unknown endpoint or method."})
			return
		}
		h.ServeHTTP(w, r)
	})
}
