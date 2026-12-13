package projects

import "github.com/syntrofic/syntrofic-tex/backend/internal/imagestore"

const maxImageBytes = imagestore.MaxImageBytes

// Type and constructor aliases preserving the public projects API after
// extracting the standalone internal/imagestore package.
type (
	ImageStore   = imagestore.Store
	S3Config     = imagestore.S3Config
	MemoryImages = imagestore.Memory
)

var (
	ErrImageStoreUnavailable = imagestore.ErrUnavailable
	errImageRejected         = imagestore.ErrRejected

	ImageStoreFromEnv      = imagestore.FromEnv
	NewS3ImageStore        = imagestore.NewS3
	NewMemoryImageStore    = imagestore.NewMemory
	NewDirectoryImageStore = imagestore.NewDirectory
)
