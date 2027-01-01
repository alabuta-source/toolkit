package aws

import (
	"mime/multipart"
	"time"
)

type UploadParams struct {
	// Folder groups the image inside the bucket, example: "banners", "avatar" or "banners/home".
	Folder     string
	File       multipart.File
	FileHeader *multipart.FileHeader
}

// Object is an image stored in the bucket.
// Persist the Key: the URL is presigned, expires at ExpiresAt and must be generated again from the Key.
type Object struct {
	Key          string    `json:"key"`
	URL          string    `json:"url"`
	ExpiresAt    time.Time `json:"expires_at"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"last_modified"`
}

type BucketConfig struct {
	// AccessKey and SecretKey are static credentials. Leave both empty to use the default AWS chain:
	// environment variables, shared config files and the IAM role of the machine.
	AccessKey  string
	SecretKey  string
	BucketName string
	Region     string
	// URLExpiration is how long a presigned URL stays valid. Defaults to 24h, max 7 days.
	URLExpiration time.Duration
	// MaxFileSize is the largest image Upload accepts, in bytes. Defaults to 4MB, max 20MB.
	MaxFileSize int64
	// CacheControl is saved with every image and returned when it is downloaded.
	// Defaults to a one-year immutable cache: a key is never reused, so its content never changes.
	CacheControl string
}
