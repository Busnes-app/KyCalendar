package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// healthcheck is the image's HEALTHCHECK: the runtime image has no shell or wget, so the
// binary asks its own /healthz on loopback. It fails unless the answer is 200.
func healthcheck() error {
	port := 8080 // config.Load: KY_PORT, then PORT, then 8080
	for _, key := range []string{"PORT", "KY_PORT"} {
		if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key))); err == nil {
			port = n
		}
	}
	client := http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{}} // no proxy
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/healthz")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s", resp.Status)
	}
	return nil
}
