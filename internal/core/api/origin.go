package api

import (
	"net/http"
	"strings"
)

func RefuseCrossOrigin(next http.Handler, refuse http.HandlerFunc) http.Handler {
	protection := http.NewCrossOriginProtection()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !carriesToken(r) && protection.Check(r) != nil {
			refuse(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func carriesToken(r *http.Request) bool {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return token != "" && (strings.EqualFold(scheme, "Bearer") || strings.EqualFold(scheme, "Token"))
}
