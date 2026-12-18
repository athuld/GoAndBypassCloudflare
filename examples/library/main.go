package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"
)

func main() {
	cfg := goandbypasscloudflare.DefaultConfig()
	cfg.BrowserCount = 1

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	b, err := goandbypasscloudflare.NewCFBypasser(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if err := b.Start(ctx); err != nil {
		log.Fatal(err)
	}
	defer b.Cleanup()

	// Clearance cookies and user agent for a protected page.
	data, err := b.GetOrGenerateCookies(ctx, "https://example.com", "", false)
	if err == nil && data != nil {
		fmt.Println("cookies:", len(data.Cookies), "ua:", data.UserAgent)
	}

	// Rendered HTML after the challenge settles.
	page, err := b.GetOrGenerateHTML(ctx, "https://example.com", "", false)
	if err == nil && page != nil {
		fmt.Println("html bytes:", len(page.HTML))
	}

	// Mirror a request through the TLS-impersonating client.
	resp, err := b.MirrorRequest(ctx, goandbypasscloudflare.MirrorInput{
		Method:   http.MethodPost,
		Hostname: "example.com",
		Path:     "/api/submit",
		Headers:  http.Header{"Content-Type": {"application/json"}},
		Body:     []byte(`{"key":"value"}`),
	})
	if err == nil && resp != nil {
		fmt.Println("mirror status:", resp.StatusCode, "bytes:", len(resp.Body))
	}
	fmt.Println("pool:", b.PoolStats())
}
