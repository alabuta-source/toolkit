package aws

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"mime/multipart"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// BucketService stores images in a private bucket and hands out presigned URLs, which the app can
// render without credentials until they expire. The same object gets the same URL inside a signing
// window of half the expiration, so the app can cache the image by URL.
type BucketService interface {
	// Upload saves the image inside params.Folder and returns its key and presigned URL.
	// The content type is detected from the file content: png, jpeg or webp, up to BucketConfig.MaxFileSize.
	Upload(ctx context.Context, params *UploadParams) (*Object, error)

	// GetFile checks that the image exists and returns its presigned URL, or ErrNotFound.
	GetFile(ctx context.Context, key string) (*Object, error)

	// SignURL returns the presigned URL of a key without calling the bucket, so it does not check that
	// the image exists and leaves Size and LastModified empty. Use it to serve keys you have persisted.
	SignURL(ctx context.Context, key string) (*Object, error)

	// SignURLs is SignURL for several keys, returned in the same order. An invalid key fails them all.
	SignURLs(ctx context.Context, keys []string) ([]Object, error)

	// ListFolder returns every image directly inside the folder, without its subfolders,
	// the most recently modified first.
	ListFolder(ctx context.Context, folder string) ([]Object, error)

	// DeleteFile removes a single image. Deleting a key that does not exist is not an error.
	DeleteFile(ctx context.Context, key string) error
}

type s3API interface {
	s3.ListObjectsV2APIClient
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	HeadObject(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	DeleteObject(ctx context.Context, params *s3.DeleteObjectInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
}

type objectPresigner interface {
	PresignGetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

type awsBucket struct {
	s3Client     s3API
	presigner    objectPresigner
	signer       *v4.Signer
	bucketName   string
	expiration   time.Duration
	maxFileSize  int64
	cacheControl string
	now          func() time.Time
}

func NewAwsBucket(configs *BucketConfig) (BucketService, error) {
	if configs.BucketName == "" || configs.Region == "" {
		return nil, errors.New("the bucket name and region are required")
	}

	expiration := configs.URLExpiration
	if expiration == 0 {
		expiration = defaultURLExpiration
	}
	if expiration < 2*time.Second || expiration > maxURLExpiration {
		return nil, fmt.Errorf("invalid URL expiration %s, it must be between 2s and %s", expiration, maxURLExpiration)
	}

	maxFileSize := configs.MaxFileSize
	if maxFileSize == 0 {
		maxFileSize = defaultMaxFileSize
	}
	if maxFileSize < 0 || maxFileSize > maxFileSizeLimit {
		return nil, fmt.Errorf("invalid max file size %d, it must be between 1 and %d bytes [20MB]", maxFileSize, maxFileSizeLimit)
	}

	cacheControl := configs.CacheControl
	if cacheControl == "" {
		cacheControl = defaultCacheControl
	}

	credentials, err := credentialsProvider(configs)
	if err != nil {
		return nil, err
	}

	client := s3.New(s3.Options{
		Region:      configs.Region,
		Credentials: credentials,
	})
	return &awsBucket{
		s3Client:  client,
		presigner: s3.NewPresignClient(client),
		// Same options as the S3 default presigner.
		signer: v4.NewSigner(func(so *v4.SignerOptions) {
			so.DisableURIPathEscaping = true
		}),
		bucketName:   configs.BucketName,
		expiration:   expiration,
		maxFileSize:  maxFileSize,
		cacheControl: cacheControl,
		now:          brasiliaTime,
	}, nil
}

// credentialsProvider uses the static keys when both are set, and the default AWS chain when both are empty.
// The chain is resolved on the first request, so a missing credential fails there, not here.
func credentialsProvider(configs *BucketConfig) (aws.CredentialsProvider, error) {
	if configs.AccessKey != "" && configs.SecretKey != "" {
		cred := aws.Credentials{
			AccessKeyID:     configs.AccessKey,
			SecretAccessKey: configs.SecretKey,
		}
		return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return cred, nil
		}), nil
	}
	if configs.AccessKey != "" || configs.SecretKey != "" {
		return nil, errors.New("set both the access key and the secret key, or neither to use the default AWS chain")
	}

	defaults, err := config.LoadDefaultConfig(context.Background(), config.WithRegion(configs.Region))
	if err != nil {
		return nil, fmt.Errorf("error loading the default AWS config: %w", err)
	}
	return defaults.Credentials, nil
}

func (bucket *awsBucket) Upload(ctx context.Context, params *UploadParams) (*Object, error) {
	if params == nil || params.File == nil || params.FileHeader == nil {
		return nil, errors.New("the file is required")
	}

	defer func(File multipart.File) {
		err := File.Close()
		if err != nil {
			log.Println("[toolkit.Upload] error closing the multipart file")
		}
	}(params.File)

	folder, err := normalizeFolder(params.Folder)
	if err != nil {
		return nil, err
	}

	if params.FileHeader.Size > bucket.maxFileSize {
		return nil, fmt.Errorf("%w, max len: %d bytes", ErrFileTooLarge, bucket.maxFileSize)
	}

	contentType, err := detectContentType(params.File)
	if err != nil {
		return nil, err
	}

	key := buildKey(folder, contentType)
	_, err = bucket.s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(bucket.bucketName),
		Key:           aws.String(key),
		Body:          params.File,
		ContentLength: aws.Int64(params.FileHeader.Size),
		ContentType:   aws.String(contentType),
		CacheControl:  aws.String(bucket.cacheControl),
	})
	if err != nil {
		return nil, fmt.Errorf("error uploading the file to the bucket %s: %w", bucket.bucketName, err)
	}

	object := Object{
		Key:          key,
		Size:         params.FileHeader.Size,
		LastModified: bucket.now(),
	}
	if err = bucket.sign(ctx, &object); err != nil {
		return nil, err
	}
	return &object, nil
}

func (bucket *awsBucket) GetFile(ctx context.Context, key string) (*Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}

	head, err := bucket.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket.bucketName),
		Key:    aws.String(key),
	})
	if err != nil {
		var notFound *types.NotFound
		if errors.As(err, &notFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("error loading the file %s: %w", key, err)
	}

	object := Object{
		Key:          key,
		Size:         aws.ToInt64(head.ContentLength),
		LastModified: aws.ToTime(head.LastModified),
	}
	if err = bucket.sign(ctx, &object); err != nil {
		return nil, err
	}
	return &object, nil
}

func (bucket *awsBucket) SignURL(ctx context.Context, key string) (*Object, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}

	object := Object{Key: key}
	if err := bucket.sign(ctx, &object); err != nil {
		return nil, err
	}
	return &object, nil
}

func (bucket *awsBucket) SignURLs(ctx context.Context, keys []string) ([]Object, error) {
	for _, key := range keys {
		if err := validateKey(key); err != nil {
			return nil, fmt.Errorf("%w: %q", err, key)
		}
	}

	objects := make([]Object, len(keys))
	for i, key := range keys {
		objects[i].Key = key
		if err := bucket.sign(ctx, &objects[i]); err != nil {
			return nil, err
		}
	}
	return objects, nil
}

func (bucket *awsBucket) ListFolder(ctx context.Context, folder string) ([]Object, error) {
	folder, err := normalizeFolder(folder)
	if err != nil {
		return nil, err
	}

	prefix := folder + "/"
	paginator := s3.NewListObjectsV2Paginator(bucket.s3Client, &s3.ListObjectsV2Input{
		Bucket:    aws.String(bucket.bucketName),
		Prefix:    aws.String(prefix),
		Delimiter: aws.String("/"),
	})

	objects := make([]Object, 0)
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("error listing the folder %s in the bucket %s: %w", folder, bucket.bucketName, err)
		}

		for _, content := range page.Contents {
			key := aws.ToString(content.Key)
			if key == prefix {
				continue // folder marker created by the console
			}

			object := Object{
				Key:          key,
				Size:         aws.ToInt64(content.Size),
				LastModified: aws.ToTime(content.LastModified),
			}
			if err = bucket.sign(ctx, &object); err != nil {
				return nil, err
			}
			objects = append(objects, object)
		}
	}

	// S3 lists by key, which is a random UUID. The key breaks ties so the order never changes between calls.
	slices.SortFunc(objects, func(a, b Object) int {
		if c := b.LastModified.Compare(a.LastModified); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
	return objects, nil
}

func (bucket *awsBucket) DeleteFile(ctx context.Context, key string) error {
	if err := validateKey(key); err != nil {
		return err
	}

	_, err := bucket.s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(bucket.bucketName),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("error deleting the file %s: %w", key, err)
	}
	return nil
}

// sign fills the presigned URL of the object, signed at the start of the current signing window.
func (bucket *awsBucket) sign(ctx context.Context, object *Object) error {
	signedAt := bucket.now().Truncate(signingWindow(bucket.expiration))

	request, err := bucket.presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket.bucketName),
		Key:    aws.String(object.Key),
	}, func(options *s3.PresignOptions) {
		options.Expires = bucket.expiration
		options.Presigner = fixedTimePresigner{signer: bucket.signer, signedAt: signedAt.UTC()}
	})
	if err != nil {
		return fmt.Errorf("error signing the URL of the file %s: %w", object.Key, err)
	}

	object.URL = request.URL
	object.ExpiresAt = signedAt.Add(bucket.expiration)
	return nil
}
