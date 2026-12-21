package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	goandbypasscloudflare "github.com/athuld/GoAndBypassCloudflare"
)

func main() {
	cfg := goandbypasscloudflare.DefaultConfig()
	cfg.BrowserCount = 2
	cfg.CacheEnabled = true

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := goandbypasscloudflare.Start(ctx, cfg, goandbypasscloudflare.DefaultListenAddr); err != nil {
		log.Fatal(err)
	}
}
