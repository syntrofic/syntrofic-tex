package main

import (
	"os"

	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

func configuredCompileProfiles() (texprofiles.Catalog, error) {
	catalog, err := texprofiles.Parse(
		os.Getenv("SYNTROFIC_TEX_TEXLIVE_PROFILES"), os.Getenv("SYNTROFIC_TEX_TEXLIVE_DEFAULT"),
		os.Getenv("SYNTROFIC_TEX_PNG2PDF_IMAGE"), os.Getenv("SYNTROFIC_TEX_PNG2PDF_MIN_BYTES"),
	)
	if err != nil {
		return texprofiles.Catalog{}, err
	}
	return catalog.WithCompileTimeout(os.Getenv("SYNTROFIC_TEX_COMPILE_TIMEOUT_SECONDS"))
}
