package files3

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tekig/clerk/internal/block2"
	"github.com/tekig/clerk/internal/pb"
	"github.com/tekig/clerk/internal/uuid"
)

// fakeS3 implements the part of the S3 API used by Storage, path style, bucket `bucket`.
type fakeS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	parts    map[int][]byte
	requests []*http.Request
	fail     string // reject requests for objects with this name
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r)

	q := r.URL.Query()
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/bucket"), "/")

	switch {
	case f.fail != "" && strings.HasSuffix(r.URL.Path, "/"+f.fail):
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		var prefixes []string
		for k := range f.objects {
			p := k[:strings.Index(k, "/")+1]
			if !slices.Contains(prefixes, p) {
				prefixes = append(prefixes, p)
			}
		}
		slices.Sort(prefixes)

		// One prefix per page to check pagination
		i, _ := strconv.Atoi(q.Get("continuation-token"))
		fmt.Fprint(w, "<ListBucketResult>")
		if i < len(prefixes) {
			fmt.Fprintf(w, "<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>", prefixes[i])
		}
		if i+1 < len(prefixes) {
			fmt.Fprintf(w, "<IsTruncated>true</IsTruncated><NextContinuationToken>%d</NextContinuationToken>", i+1)
		}
		fmt.Fprint(w, "</ListBucketResult>")
	case r.Method == http.MethodGet:
		data, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, "<Error><Code>NoSuchKey</Code></Error>")
			return
		}
		// Invalid ranges are ignored, as S3 does
		var start, end int
		if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n > 0 && (n == 1 || end >= start) {
			if n == 1 || end >= len(data) {
				end = len(data) - 1
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			data = data[start : end+1]
		}
		w.Write(data)
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.parts = map[int][]byte{}
		fmt.Fprint(w, "<InitiateMultipartUploadResult><UploadId>1</UploadId></InitiateMultipartUploadResult>")
	case r.Method == http.MethodPut && q.Has("partNumber"):
		n, _ := strconv.Atoi(q.Get("partNumber"))
		f.parts[n] = body
		w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(body)))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		var req struct {
			Part []struct{ PartNumber int }
		}
		xml.Unmarshal(body, &req)
		var data []byte
		for _, p := range req.Part {
			data = append(data, f.parts[p.PartNumber]...)
		}
		f.objects[key] = data
		fmt.Fprint(w, "<CompleteMultipartUploadResult></CompleteMultipartUploadResult>")
	case r.Method == http.MethodPut:
		f.objects[key] = body
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func newStorage(t *testing.T) (*Storage, *fakeS3) {
	t.Helper()

	fake := &fakeS3{objects: map[string][]byte{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)

	s, err := NewStorage(StorageConfig{
		TempDir:      t.TempDir(),
		Endpoint:     server.URL,
		Bucket:       "bucket",
		AccessKey:    "key",
		AccessSecret: "secret",
		Region:       "us-east-1",
	})
	if err != nil {
		t.Fatalf("new storage: %v", err)
	}

	return s, fake
}

func write(t *testing.T, s *Storage, block, name string, data []byte) {
	t.Helper()

	w, err := s.Write(context.Background(), block, name)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	// Many small writes, as block2 does
	for chunk := range slices.Chunk(data, 64*1024) {
		if _, err := w.Write(chunk); err != nil {
			t.Fatalf("write chunk: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func read(r io.ReadCloser, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer r.Close()

	return io.ReadAll(r)
}

func TestStorage_WriteRead(t *testing.T) {
	ctx := context.Background()

	for _, tt := range []struct {
		name string
		size int
	}{
		{"empty", 0},
		{"single", 100},
		{"multipart", 11 * 1024 * 1024},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, fake := newStorage(t)
			data := bytes.Repeat([]byte("0123456789"), tt.size/10)

			write(t, s, "block", "data", data)

			if !bytes.Equal(fake.objects["block/data"], data) {
				t.Fatalf("uploaded %d bytes, want %d", len(fake.objects["block/data"]), len(data))
			}
			// S3 compatible storages may not support default checksums of the SDK
			for _, r := range fake.requests {
				for h := range r.Header {
					if strings.Contains(strings.ToLower(h), "checksum") || h == "X-Amz-Trailer" {
						t.Errorf("unexpected header %s in %s %s", h, r.Method, r.URL)
					}
				}
			}

			got, err := read(s.Read(ctx, "block", "data"))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !bytes.Equal(got, data) {
				t.Errorf("read %d bytes, want %d", len(got), len(data))
			}
		})
	}
}

func TestStorage_ReadRange(t *testing.T) {
	s, _ := newStorage(t)
	write(t, s, "block", "data", []byte("0123456789"))

	for _, tt := range []struct {
		offset, size int
		want         string
	}{
		{0, -1, "0123456789"},
		{3, -1, "3456789"},
		{0, 4, "0123"},
		{3, 4, "3456"},
		{8, 4, "89"},
		{3, 0, ""},
	} {
		got, err := read(s.ReadRange(context.Background(), "block", "data", tt.offset, tt.size))
		if err != nil {
			t.Fatalf("read range(%d, %d): %v", tt.offset, tt.size, err)
		}
		if string(got) != tt.want {
			t.Errorf("read range(%d, %d) = %q, want %q", tt.offset, tt.size, got, tt.want)
		}
	}
}

func TestStorage_ReadMissing(t *testing.T) {
	s, _ := newStorage(t)

	if _, err := read(s.Read(context.Background(), "block", "data")); err == nil {
		t.Errorf("read missing object: expected error")
	}
}

func TestStorage_Blocks(t *testing.T) {
	s, _ := newStorage(t)
	for _, block := range []string{"a", "b", "c"} {
		write(t, s, block, "data", []byte("data"))
		write(t, s, block, "index", []byte("index"))
	}

	got, err := s.Blocks(context.Background())
	if err != nil {
		t.Fatalf("blocks: %v", err)
	}
	if want := []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Errorf("blocks = %v, want %v", got, want)
	}
}

// A failed upload is returned by Close and must not leave files on the disk.
func TestStorage_BlockUploadFailed(t *testing.T) {
	for _, tt := range []struct {
		name   string
		fail   string
		events int // 1MiB each
	}{
		{"data", "data", 1},
		{"data during write", "data", 20},
		{"index", "index", 1},
		{"bloom", "bloom", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, fake := newStorage(t)
			fake.fail = tt.fail

			b, err := block2.NewBlock(s, "block")
			if err != nil {
				t.Fatalf("new block: %v", err)
			}

			// Random value, so it is not compressed
			random := make([]byte, 512*1024)
			rand.Read(random)
			value := &pb.Attribute_AsString{AsString: hex.EncodeToString(random)}
			for range tt.events {
				id := uuid.New()
				// Fails after the upload has failed
				_ = b.Write(&pb.Event{Id: id[:], Attributes: []*pb.Attribute{{Value: value}}})
			}

			if err := b.Close(); err == nil {
				t.Errorf("close: expected upload error")
			}

			left, err := os.ReadDir(s.tmp)
			if err != nil {
				t.Fatalf("read dir: %v", err)
			}
			if len(left) != 0 {
				files, _ := os.ReadDir(s.tmp + "/block")
				t.Errorf("files are left on the disk: %v", files)
			}
		})
	}
}
