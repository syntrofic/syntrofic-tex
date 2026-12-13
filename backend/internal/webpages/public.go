package webpages

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
)

func (s *Service) publicPage(r *http.Request) pageData {
	var random [24]byte
	rand.Read(random[:])
	page := pageData{
		CSRFToken:              s.csrf(r),
		ScriptNonce:            base64.StdEncoding.EncodeToString(random[:]),
		WikiEnabled:            s.wikiEnabled,
		PublicURL:              s.publicURL,
		SymbolPaletteAvailable: true,
	}
	s.addTemplateGallery(&page)
	return page
}
