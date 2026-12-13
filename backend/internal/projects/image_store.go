package projects

import "github.com/syntrofic/syntrofic-tex/backend/internal/blobstore"

const maxImageBytes = blobstore.MaxImageBytes

// Type and constructor aliases preserving the public projects API backed by
// the unified internal/blobstore package.
type (
	ImageStore   = blobstore.Store
	S3Config     = blobstore.S3Config
	MemoryImages = blobstore.Memory
)

var (
	ErrImageStoreUnavailable = blobstore.ErrUnavailable
	errImageRejected         = blobstore.ErrRejected

	ImageStoreFromEnv      = blobstore.FromEnv
	NewS3ImageStore        = blobstore.NewS3
	NewMemoryImageStore    = blobstore.NewMemory
	NewDirectoryImageStore = blobstore.NewDirectory
)
