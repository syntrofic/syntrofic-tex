package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/learn"
	"github.com/syntrofic/syntrofic-tex/backend/internal/webpages"
)

func registerLearnPages(router *http.ServeMux, pages *webpages.Service, fetch func(context.Context, string, int64) ([]byte, error)) error {
	if os.Getenv("SYNTROFIC_TEX_ENABLE_LEARN") != "true" {
		return nil
	}
	var age time.Duration
	if value := os.Getenv("SYNTROFIC_TEX_LEARN_CACHE_AGE"); value != "" {
		var err error
		age, err = time.ParseDuration(value)
		if err != nil || age <= 0 {
			return fmt.Errorf("SYNTROFIC_TEX_LEARN_CACHE_AGE must be a positive duration")
		}
	}
	wiki, err := learn.New(learn.Config{
		BaseURL: os.Getenv("SYNTROFIC_TEX_LEARN_URL"), CacheDir: os.Getenv("SYNTROFIC_TEX_LEARN_CACHE_DIR"),
		CacheAge: age, Fetch: fetch,
	})
	if err != nil {
		return err
	}
	return pages.RegisterLearn(router, wiki)
}
