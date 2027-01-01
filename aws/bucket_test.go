package aws

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

var (
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 600)...)
	jpegBytes = append([]byte("\xff\xd8\xff\xe0"), bytes.Repeat([]byte{1}, 600)...)
	webpBytes = append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), bytes.Repeat([]byte{1}, 600)...)
)

type fakeFile struct {
	*bytes.Reader
	closed bool
}

func (f *fakeFile) Close() error {
	f.closed = true
	return nil
}

func newFile(content []byte) (*fakeFile, *multipart.FileHeader) {
	return &fakeFile{Reader: bytes.NewReader(content)}, &multipart.FileHeader{Size: int64(len(content))}
}

type fakeS3 struct {
	putInputs    []*s3.PutObjectInput
	putBodies    [][]byte
	headErr      error
	headCalls    int
	listInputs   []*s3.ListObjectsV2Input
	listPages    []*s3.ListObjectsV2Output
	deleteInputs []*s3.DeleteObjectInput
}

func (f *fakeS3) PutObject(_ context.Context, params *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	body, _ := io.ReadAll(params.Body)
	f.putInputs = append(f.putInputs, params)
	f.putBodies = append(f.putBodies, body)
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) HeadObject(_ context.Context, _ *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.headCalls++
	if f.headErr != nil {
		return nil, f.headErr
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(42), LastModified: aws.Time(time.Unix(0, 0))}, nil
}

func (f *fakeS3) ListObjectsV2(_ context.Context, params *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.listInputs = append(f.listInputs, params)
	page := f.listPages[len(f.listInputs)-1]
	return page, nil
}

func (f *fakeS3) DeleteObject(_ context.Context, params *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.deleteInputs = append(f.deleteInputs, params)
	return &s3.DeleteObjectOutput{}, nil
}

// newTestBucket uses a real presign client: presigning is local and needs no network.
func newTestBucket(fake *fakeS3, now *time.Time) *awsBucket {
	client := s3.New(s3.Options{
		Region: "us-west-2",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret"}, nil
		}),
	})
	return &awsBucket{
		s3Client:  fake,
		presigner: s3.NewPresignClient(client),
		signer: v4.NewSigner(func(so *v4.SignerOptions) {
			so.DisableURIPathEscaping = true
		}),
		bucketName:   "olm-images",
		expiration:   defaultURLExpiration,
		maxFileSize:  defaultMaxFileSize,
		cacheControl: defaultCacheControl,
		now:          func() time.Time { return *now },
	}
}

func windowStart() time.Time {
	return time.Date(2026, 11, 22, 15, 30, 0, 0, time.UTC).Truncate(12 * time.Hour)
}

func TestUploadSavesInsideFolderWithDetectedContentType(t *testing.T) {
	fake := &fakeS3{}
	now := windowStart().Add(time.Hour)
	bucket := newTestBucket(fake, &now)
	file, header := newFile(pngBytes)
	header.Header = map[string][]string{"Content-Type": {"text/html"}}

	object, err := bucket.Upload(context.Background(), &UploadParams{Folder: " /banners/home/ ", File: file, FileHeader: header})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !strings.HasPrefix(object.Key, "banners/home/") || !strings.HasSuffix(object.Key, ".png") {
		t.Errorf("unexpected key %q", object.Key)
	}
	input := fake.putInputs[0]
	if aws.ToString(input.Key) != object.Key || aws.ToString(input.Bucket) != "olm-images" {
		t.Errorf("unexpected put input key=%q bucket=%q", aws.ToString(input.Key), aws.ToString(input.Bucket))
	}
	if aws.ToString(input.ContentType) != "image/png" {
		t.Errorf("content type must come from the content, got %q", aws.ToString(input.ContentType))
	}
	if aws.ToString(input.CacheControl) != defaultCacheControl {
		t.Errorf("unexpected cache control %q", aws.ToString(input.CacheControl))
	}
	if !bytes.Equal(fake.putBodies[0], pngBytes) {
		t.Error("the whole file must be uploaded from the start")
	}
	if !file.closed {
		t.Error("the file must be closed")
	}

	signed, _ := url.Parse(object.URL)
	query := signed.Query()
	if signed.Scheme != "https" || signed.Host != "olm-images.s3.us-west-2.amazonaws.com" || signed.Path != "/"+object.Key {
		t.Errorf("unexpected URL %s", object.URL)
	}
	if query.Get("X-Amz-Expires") != "86400" || query.Get("X-Amz-Signature") == "" {
		t.Errorf("URL is not presigned for 24h: %s", object.URL)
	}
	if !object.ExpiresAt.Equal(windowStart().Add(24 * time.Hour)) {
		t.Errorf("unexpected expiration %s", object.ExpiresAt)
	}
}

func TestUploadAcceptsJpegAndWebp(t *testing.T) {
	cases := map[string]struct {
		content     []byte
		contentType string
		extension   string
	}{
		"jpeg": {jpegBytes, "image/jpeg", ".jpg"},
		"webp": {webpBytes, "image/webp", ".webp"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeS3{}
			now := windowStart()
			file, header := newFile(tc.content)

			object, err := newTestBucket(fake, &now).Upload(context.Background(), &UploadParams{Folder: "avatar", File: file, FileHeader: header})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.HasSuffix(object.Key, tc.extension) || aws.ToString(fake.putInputs[0].ContentType) != tc.contentType {
				t.Errorf("unexpected key %q or content type %q", object.Key, aws.ToString(fake.putInputs[0].ContentType))
			}
		})
	}
}

func TestUploadRejectsInvalidInput(t *testing.T) {
	cases := map[string]struct {
		folder  string
		content []byte
		size    int64
		want    error
	}{
		"html":        {"banners", []byte("<html><body>hi</body></html>"), 0, ErrInvalidContentType},
		"svg":         {"banners", []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"></svg>`), 0, ErrInvalidContentType},
		"too large":   {"banners", pngBytes, defaultMaxFileSize + 1, ErrFileTooLarge},
		"no folder":   {"", pngBytes, 0, ErrInvalidFolder},
		"only slash":  {"/", pngBytes, 0, ErrInvalidFolder},
		"parent":      {"../banners", pngBytes, 0, ErrInvalidFolder},
		"empty level": {"banners//home", pngBytes, 0, ErrInvalidFolder},
		"dot level":   {"banners/./home", pngBytes, 0, ErrInvalidFolder},
		"space":       {"my banners", pngBytes, 0, ErrInvalidFolder},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := &fakeS3{}
			now := windowStart()
			file, header := newFile(tc.content)
			if tc.size > 0 {
				header.Size = tc.size
			}

			_, err := newTestBucket(fake, &now).Upload(context.Background(), &UploadParams{Folder: tc.folder, File: file, FileHeader: header})
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if len(fake.putInputs) != 0 {
				t.Error("nothing must be uploaded")
			}
			if !file.closed {
				t.Error("the file must be closed")
			}
		})
	}
}

func TestGetFile(t *testing.T) {
	now := windowStart()

	object, err := newTestBucket(&fakeS3{}, &now).GetFile(context.Background(), "banners/a.png")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if object.Key != "banners/a.png" || object.Size != 42 || !strings.Contains(object.URL, "X-Amz-Signature=") {
		t.Errorf("unexpected object %+v", object)
	}

	notFound := &fakeS3{headErr: fmt.Errorf("operation error S3: HeadObject: %w", &types.NotFound{})}
	if _, err = newTestBucket(notFound, &now).GetFile(context.Background(), "banners/missing.png"); !errors.Is(err, ErrNotFound) {
		t.Errorf("want ErrNotFound, got %v", err)
	}

	for _, key := range []string{"", "/banners/a.png", "banners/", "../a.png"} {
		if _, err = newTestBucket(&fakeS3{}, &now).GetFile(context.Background(), key); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("key %q: want ErrInvalidKey, got %v", key, err)
		}
	}
}

func TestUploadUsesTheConfiguredMaxFileSize(t *testing.T) {
	fake := &fakeS3{}
	now := windowStart()
	bucket := newTestBucket(fake, &now)
	bucket.maxFileSize = int64(len(pngBytes)) - 1
	file, header := newFile(pngBytes)

	_, err := bucket.Upload(context.Background(), &UploadParams{Folder: "banners", File: file, FileHeader: header})
	if !errors.Is(err, ErrFileTooLarge) || !strings.Contains(err.Error(), fmt.Sprint(bucket.maxFileSize)) {
		t.Fatalf("want ErrFileTooLarge naming the limit, got %v", err)
	}

	bucket.maxFileSize = int64(len(pngBytes))
	file, header = newFile(pngBytes)
	if _, err = bucket.Upload(context.Background(), &UploadParams{Folder: "banners", File: file, FileHeader: header}); err != nil {
		t.Fatalf("a file at the limit must be accepted, got %v", err)
	}
}

func TestSignURLDoesNotCallTheBucket(t *testing.T) {
	fake := &fakeS3{}
	now := windowStart().Add(time.Hour)
	bucket := newTestBucket(fake, &now)

	object, err := bucket.SignURL(context.Background(), "banners/a.png")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if fake.headCalls != 0 || len(fake.listInputs) != 0 {
		t.Error("SignURL must not call the bucket")
	}
	if object.Key != "banners/a.png" || !strings.Contains(object.URL, "X-Amz-Signature=") {
		t.Errorf("unexpected object %+v", object)
	}
	if !object.ExpiresAt.Equal(windowStart().Add(24 * time.Hour)) {
		t.Errorf("unexpected expiration %s", object.ExpiresAt)
	}

	fromGet, _ := bucket.GetFile(context.Background(), "banners/a.png")
	if fromGet.URL != object.URL {
		t.Error("SignURL and GetFile must hand out the same URL inside a window")
	}

	for _, key := range []string{"", "/banners/a.png", "banners/", "../a.png"} {
		if _, err = bucket.SignURL(context.Background(), key); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("key %q: want ErrInvalidKey, got %v", key, err)
		}
	}
}

func TestSignURLsKeepsTheOrder(t *testing.T) {
	fake := &fakeS3{}
	now := windowStart()
	bucket := newTestBucket(fake, &now)
	keys := []string{"banners/c.png", "banners/a.png", "banners/b.webp"}

	objects, err := bucket.SignURLs(context.Background(), keys)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(objects) != len(keys) {
		t.Fatalf("want %d objects, got %d", len(keys), len(objects))
	}
	for i, object := range objects {
		if object.Key != keys[i] || !strings.Contains(object.URL, "/"+keys[i]+"?") {
			t.Errorf("object %d: unexpected %+v", i, object)
		}
	}
	if fake.headCalls != 0 {
		t.Error("SignURLs must not call the bucket")
	}

	if _, err = bucket.SignURLs(context.Background(), []string{"banners/a.png", "../x.png"}); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("want ErrInvalidKey, got %v", err)
	}
	if objects, err = bucket.SignURLs(context.Background(), nil); err != nil || objects == nil || len(objects) != 0 {
		t.Errorf("want an empty slice, got %v, %v", objects, err)
	}
}

func TestListFolderReadsEveryPage(t *testing.T) {
	fake := &fakeS3{listPages: []*s3.ListObjectsV2Output{
		{
			Contents: []types.Object{
				{Key: aws.String("banners/"), Size: aws.Int64(0)},
				{Key: aws.String("banners/a.png"), Size: aws.Int64(10), LastModified: aws.Time(time.Unix(200, 0))},
			},
			IsTruncated:           aws.Bool(true),
			NextContinuationToken: aws.String("next"),
		},
		{
			Contents:    []types.Object{{Key: aws.String("banners/b.jpg"), Size: aws.Int64(20), LastModified: aws.Time(time.Unix(100, 0))}},
			IsTruncated: aws.Bool(false),
		},
	}}
	now := windowStart()

	objects, err := newTestBucket(fake, &now).ListFolder(context.Background(), "banners/")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(objects) != 2 || objects[0].Key != "banners/a.png" || objects[1].Key != "banners/b.jpg" {
		t.Fatalf("unexpected objects %+v", objects)
	}
	for _, object := range objects {
		if !strings.Contains(object.URL, "X-Amz-Signature=") {
			t.Errorf("object %s is not presigned", object.Key)
		}
	}
	first := fake.listInputs[0]
	if aws.ToString(first.Prefix) != "banners/" || aws.ToString(first.Delimiter) != "/" {
		t.Errorf("unexpected prefix %q or delimiter %q", aws.ToString(first.Prefix), aws.ToString(first.Delimiter))
	}
	if aws.ToString(fake.listInputs[1].ContinuationToken) != "next" {
		t.Error("the second page must use the continuation token")
	}
}

func TestListFolderSortsNewestFirst(t *testing.T) {
	fake := &fakeS3{listPages: []*s3.ListObjectsV2Output{{
		Contents: []types.Object{
			{Key: aws.String("banners/old.png"), LastModified: aws.Time(time.Unix(100, 0))},
			{Key: aws.String("banners/tie-b.png"), LastModified: aws.Time(time.Unix(200, 0))},
			{Key: aws.String("banners/new.png"), LastModified: aws.Time(time.Unix(300, 0))},
			{Key: aws.String("banners/tie-a.png"), LastModified: aws.Time(time.Unix(200, 0))},
		},
		IsTruncated: aws.Bool(false),
	}}}
	now := windowStart()

	objects, err := newTestBucket(fake, &now).ListFolder(context.Background(), "banners")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{"banners/new.png", "banners/tie-a.png", "banners/tie-b.png", "banners/old.png"}
	for i, object := range objects {
		if object.Key != want[i] {
			t.Fatalf("position %d: want %s, got %s", i, want[i], object.Key)
		}
	}
}

func TestListFolderEmptyReturnsEmptySlice(t *testing.T) {
	fake := &fakeS3{listPages: []*s3.ListObjectsV2Output{{IsTruncated: aws.Bool(false)}}}
	now := windowStart()

	objects, err := newTestBucket(fake, &now).ListFolder(context.Background(), "avatar")
	if err != nil || objects == nil || len(objects) != 0 {
		t.Errorf("want an empty slice, got %v, %v", objects, err)
	}

	if _, err = newTestBucket(&fakeS3{}, &now).ListFolder(context.Background(), ".."); !errors.Is(err, ErrInvalidFolder) {
		t.Errorf("want ErrInvalidFolder, got %v", err)
	}
}

func TestURLIsStableInsideTheSigningWindow(t *testing.T) {
	now := windowStart().Add(time.Hour)
	bucket := newTestBucket(&fakeS3{}, &now)
	get := func() *Object {
		object, err := bucket.GetFile(context.Background(), "avatar/a.png")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return object
	}

	first := get()
	now = windowStart().Add(12*time.Hour - time.Second)
	sameWindow := get()
	now = windowStart().Add(12 * time.Hour)
	nextWindow := get()

	if first.URL != sameWindow.URL {
		t.Errorf("URL changed inside the window:\n%s\n%s", first.URL, sameWindow.URL)
	}
	if nextWindow.URL == first.URL {
		t.Error("URL must change in the next window")
	}
	if !nextWindow.ExpiresAt.Equal(windowStart().Add(36 * time.Hour)) {
		t.Errorf("unexpected expiration %s", nextWindow.ExpiresAt)
	}
	signed, _ := url.Parse(first.URL)
	if signed.Query().Get("X-Amz-Date") != windowStart().Format("20060102T150405Z") {
		t.Errorf("URL must be signed at the window start, got %s", signed.Query().Get("X-Amz-Date"))
	}
}

func TestDeleteFile(t *testing.T) {
	fake := &fakeS3{}
	now := windowStart()
	bucket := newTestBucket(fake, &now)

	if err := bucket.DeleteFile(context.Background(), "avatar/a.png"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if aws.ToString(fake.deleteInputs[0].Key) != "avatar/a.png" {
		t.Errorf("unexpected key %q", aws.ToString(fake.deleteInputs[0].Key))
	}

	if err := bucket.DeleteFile(context.Background(), "avatar/"); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("want ErrInvalidKey, got %v", err)
	}
	if len(fake.deleteInputs) != 1 {
		t.Error("an invalid key must not reach the bucket")
	}
}

func TestNewAwsBucketValidatesConfig(t *testing.T) {
	valid := BucketConfig{AccessKey: "a", SecretKey: "s", BucketName: "olm-images", Region: "us-west-2"}

	service, err := NewAwsBucket(&valid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	created := service.(*awsBucket)
	if created.expiration != defaultURLExpiration {
		t.Error("expiration must default to 24h")
	}
	if created.maxFileSize != defaultMaxFileSize || created.cacheControl != defaultCacheControl {
		t.Errorf("unexpected defaults: max file size %d, cache control %q", created.maxFileSize, created.cacheControl)
	}

	custom := valid
	custom.MaxFileSize = 10 << 20
	custom.CacheControl = "no-cache"
	service, err = NewAwsBucket(&custom)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if created = service.(*awsBucket); created.maxFileSize != 10<<20 || created.cacheControl != "no-cache" {
		t.Errorf("custom values were not kept: max file size %d, cache control %q", created.maxFileSize, created.cacheControl)
	}

	for _, size := range []int64{-1, maxFileSizeLimit + 1} {
		invalid := valid
		invalid.MaxFileSize = size
		if _, err = NewAwsBucket(&invalid); err == nil {
			t.Errorf("max file size %d must be refused", size)
		}
	}

	tooLong := valid
	tooLong.URLExpiration = maxURLExpiration + time.Second
	if _, err = NewAwsBucket(&tooLong); err == nil {
		t.Error("expiration above 7 days must be refused")
	}

	noBucket := valid
	noBucket.BucketName = ""
	if _, err = NewAwsBucket(&noBucket); err == nil {
		t.Error("an empty bucket name must be refused")
	}
}

func TestNewAwsBucketCredentials(t *testing.T) {
	// Isolates the default chain from the machine running the tests.
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/credentials")
	t.Setenv("AWS_ACCESS_KEY_ID", "ENVKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "envsecret")

	accessKey := func(configs BucketConfig) string {
		t.Helper()
		service, err := NewAwsBucket(&configs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		cred, err := service.(*awsBucket).s3Client.(*s3.Client).Options().Credentials.Retrieve(context.Background())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return cred.AccessKeyID
	}

	base := BucketConfig{BucketName: "olm-images", Region: "us-west-2"}
	if got := accessKey(base); got != "ENVKEY" {
		t.Errorf("without keys the default chain must be used, got %q", got)
	}

	static := base
	static.AccessKey, static.SecretKey = "STATIC", "secret"
	if got := accessKey(static); got != "STATIC" {
		t.Errorf("the static keys must win over the default chain, got %q", got)
	}

	for name, configs := range map[string]BucketConfig{
		"only access key": {BucketName: "olm-images", Region: "us-west-2", AccessKey: "STATIC"},
		"only secret key": {BucketName: "olm-images", Region: "us-west-2", SecretKey: "secret"},
	} {
		if _, err := NewAwsBucket(&configs); err == nil {
			t.Errorf("%s must be refused", name)
		}
	}
}
