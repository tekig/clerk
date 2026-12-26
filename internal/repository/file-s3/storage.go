package files3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// The SDK default is 8MiB, the documented default of the config is 5MiB
const defaultPartSize = 5 * 1024 * 1024

type Storage struct {
	tmp      string
	bucket   string
	client   *s3.Client
	uploader *transfermanager.Client
}

type StorageConfig struct {
	TempDir      string
	Endpoint     string
	Bucket       string
	AccessKey    string
	AccessSecret string
	Region       string
	Upload       UploadConfig
}

type UploadConfig struct {
	PartSize    int
	Concurrency int
}

func NewStorage(c StorageConfig) (*Storage, error) {
	cfg, err := config.LoadDefaultConfig(
		context.Background(),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(c.AccessKey, c.AccessSecret, "")),
		config.WithRegion(c.Region),
		// S3 compatible storages may not support checksums, which the SDK adds by default
		config.WithRequestChecksumCalculation(aws.RequestChecksumCalculationWhenRequired),
		config.WithResponseChecksumValidation(aws.ResponseChecksumValidationWhenRequired),
	)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		if c.Endpoint == "" {
			return
		}
		endpoint := c.Endpoint
		if !strings.Contains(endpoint, "://") {
			endpoint = "https://" + endpoint
		}
		o.BaseEndpoint = aws.String(endpoint)
	})

	partSize := int64(c.Upload.PartSize)
	if partSize == 0 {
		partSize = defaultPartSize
	}

	return &Storage{
		tmp:    c.TempDir,
		bucket: c.Bucket,
		client: client,
		uploader: transfermanager.New(client, func(o *transfermanager.Options) {
			o.PartSizeBytes = partSize
			o.MultipartUploadThreshold = partSize
			o.Concurrency = c.Upload.Concurrency
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		}),
	}, nil
}

func (s *Storage) Blocks(ctx context.Context) ([]string, error) {
	paginator := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket:    &s.bucket,
		Delimiter: aws.String("/"),
	})

	var blocks []string
	for paginator.HasMorePages() {
		objects, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list objects: %w", err)
		}

		for _, cp := range objects.CommonPrefixes {
			if cp.Prefix == nil {
				continue
			}
			block := strings.TrimSuffix(*cp.Prefix, "/")
			blocks = append(blocks, block)
		}
	}

	return blocks, nil
}

func (s *Storage) Read(ctx context.Context, block, name string) (io.ReadCloser, error) {
	return s.ReadRange(ctx, block, name, 0, -1)
}

func (s *Storage) ReadRange(ctx context.Context, block, name string, offset, size int) (io.ReadCloser, error) {
	f, err := os.Open(path.Join(s.tmp, block, name))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("open: %w", err)
	}
	if f != nil {
		if _, err := f.Seek(int64(offset), 1); err != nil {
			return nil, fmt.Errorf("seek: %w", err)
		}

		var r io.ReadCloser = f
		if size != -1 {
			r = newLimitedReader(f, size)
		}

		return r, nil
	}

	var byteRange *string
	switch {
	case size == 0:
		return io.NopCloser(strings.NewReader("")), nil
	case size > 0:
		// The end of the range is inclusive
		byteRange = aws.String("bytes=" + strconv.Itoa(offset) + "-" + strconv.Itoa(offset+size-1))
	case offset > 0:
		byteRange = aws.String("bytes=" + strconv.Itoa(offset) + "-")
	}

	object, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: &s.bucket,
		Key:    aws.String(path.Join(block, name)),
		Range:  byteRange,
	})
	if err != nil {
		return nil, fmt.Errorf("get object: %w", err)
	}

	return object.Body, nil
}

func (s *Storage) Write(ctx context.Context, block, name string) (io.WriteCloser, error) {
	if err := os.MkdirAll(path.Join(s.tmp, block), 0755); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}

	f, err := os.Create(path.Join(s.tmp, block, name))
	if err != nil {
		return nil, fmt.Errorf("create: %w", err)
	}

	pr, pw := io.Pipe()
	wg := sync.WaitGroup{}
	wg.Add(1)
	var uploadErr error
	go func() {
		defer wg.Done()

		_, err := s.uploader.UploadObject(ctx, &transfermanager.UploadObjectInput{
			Body:   pr,
			Bucket: &s.bucket,
			Key:    aws.String(path.Join(block, name)),
		})
		if err != nil {
			err = fmt.Errorf("upload: %w", err)
		}
		uploadErr = err
		pr.CloseWithError(err)
	}()

	return newMultiWriter(&closeWriter{
		w: f,
		after: func() error {
			err1 := os.Remove(path.Join(s.tmp, block, name))

			// Automatically delete directory when last file is deleted.
			// The error is not critical if the directory is not empty.
			// The problem is that the error returned is different for each platform.
			// To support more platforms, the error is simply ignored.
			err2 := os.Remove(path.Join(s.tmp, block))
			err2 = nil

			return errors.Join(err1, err2)
		},
	}, &closeWriter{
		w: pw,
		after: func() error {
			wg.Wait()
			return uploadErr
		},
	}), nil
}
