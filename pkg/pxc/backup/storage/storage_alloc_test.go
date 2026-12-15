package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	mib = 1 << 20

	// overheadMiB covers the HTTP request, signing and the in-process fake server (~0.4 MiB measured).
	overheadMiB = 4
)

// TestS3PutObjectAllocations checks how much memory a single small upload allocates.
func TestS3PutObjectAllocations(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 3*1024) // roughly the size of a binlog on an idle cluster

	tests := map[string]struct {
		reader      func() io.Reader
		size        int64
		maxAllocMiB uint64
	}{
		"unknown size": {
			// io.MultiReader hides Len/Seek so the upload can't learn the size, like the collector's io.Pipe
			reader:      func() io.Reader { return io.MultiReader(bytes.NewReader(data)) },
			size:        -1,
			maxAllocMiB: unknownSizePartSize/mib + overheadMiB, // one part buffer plus overhead
		},
		"known size": {
			reader: func() io.Reader { return bytes.NewReader(data) },
			size:   int64(len(data)),
			// data fits in a single part, so no additional buffer is needed
			maxAllocMiB: overheadMiB,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()

			srv := httptest.NewServer(fakeS3Handler())
			defer srv.Close()

			s := newTestS3(ctx, t, srv.URL)

			allocated := allocatedBytes(func() {
				require.NoError(t, s.PutObject(ctx, "binlog", tt.reader(), tt.size))
			})
			t.Logf("uploaded %d bytes, allocated %.1f MiB", len(data), float64(allocated)/mib)

			assert.LessOrEqual(t, allocated, tt.maxAllocMiB*mib)
		})
	}
}

func newTestS3(ctx context.Context, t *testing.T, endpoint string) Storage {
	t.Helper()

	s, err := NewS3(ctx, S3Options{
		Endpoint:              endpoint,
		AccessKeyID:           "some-access-key",
		SecretAccessKey:       "some-secret-key",
		BucketName:            "bucket",
		Region:                "us-east-1",
		ForcePathStyle:        true,
		SkipBucketExistsCheck: true,
	})
	require.NoError(t, err)

	return s
}

// allocatedBytes returns the bytes the Go heap allocated while fn ran.
func allocatedBytes(fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// fakeS3Handler accepts single and multipart uploads and discards the data.
func fakeS3Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		q := r.URL.Query()

		switch {
		case r.Method == http.MethodPost && q.Has("uploads"):
			_, _ = fmt.Fprint(w, `<InitiateMultipartUploadResult><Bucket>bucket</Bucket><Key>binlog</Key><UploadId>upload-1</UploadId></InitiateMultipartUploadResult>`)
		case r.Method == http.MethodPost && q.Has("uploadId"):
			_, _ = fmt.Fprint(w, `<CompleteMultipartUploadResult><Bucket>bucket</Bucket><Key>binlog</Key><ETag>"etag"</ETag></CompleteMultipartUploadResult>`)
		case r.Method == http.MethodPut:
			w.Header().Set("ETag", `"etag"`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotImplemented)
		}
	})
}
