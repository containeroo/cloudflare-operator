package main

import (
	"log"
	"net/http"
	"time"

	"github.com/containeroo/cloudflare-operator/test/cloudflarefake"
)

func main() {
	server := &http.Server{Addr: ":8080", Handler: cloudflarefake.New(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}
