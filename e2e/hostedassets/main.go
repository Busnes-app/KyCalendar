//go:build kyhosted

// Serve the real embedded hosted assets beside the disposable browser-test API.
package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/Busnes-app/kycalendar/web"
)

func main() {
	api, err := url.Parse("http://127.0.0.1:5392")
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	proxy := httputil.NewSingleHostReverseProxy(api)
	for _, prefix := range []string{"/api/", "/scim/", "/saml/"} {
		mux.Handle(prefix, proxy)
	}
	mux.Handle("/", web.Handler())
	server := &http.Server{Addr: "127.0.0.1:5391", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
