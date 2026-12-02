package main

import (
	"os"

	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

func configuredCompileProfiles() (texprofiles.Catalog, error) {
	return texprofiles.Parse(
		os.Getenv("SYNTROFIC_TEX_TEXLIVE_PROFILES"), os.Getenv("SYNTROFIC_TEX_TEXLIVE_DEFAULT"),
		os.Getenv("SYNTROFIC_TEX_PNG2PDF_IMAGE"), os.Getenv("SYNTROFIC_TEX_PNG2PDF_MIN_BYTES"),
	)
}
