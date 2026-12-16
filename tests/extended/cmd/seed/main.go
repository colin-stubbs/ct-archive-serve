// Command seed uploads the extended test sample archive part to an S3 bucket
// as <prefix>/<sample.Folder>/000.zip, plus objects the server's discovery
// must ignore. It reads the bucket and credentials from the same
// CT_ARCHIVE_S3_* variables as ct-archive-serve.
package main

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"ct-archive-serve/tests/extended/sample"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

func run() error {
	endpoint := os.Getenv("CT_ARCHIVE_S3_ENDPOINT")
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return fmt.Errorf("CT_ARCHIVE_S3_ENDPOINT %q: want http(s)://host[:port]", endpoint)
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(os.Getenv("CT_ARCHIVE_S3_ACCESS_KEY_ID"), os.Getenv("CT_ARCHIVE_S3_SECRET_ACCESS_KEY"), ""),
		Secure:       u.Scheme == "https",
		Region:       os.Getenv("CT_ARCHIVE_S3_REGION"),
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return fmt.Errorf("s3 client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	part, err := sample.Build()
	if err != nil {
		return err
	}
	bucket := os.Getenv("CT_ARCHIVE_S3_BUCKET")
	prefix := strings.Trim(os.Getenv("CT_ARCHIVE_S3_PREFIX"), "/")
	if prefix != "" {
		prefix += "/"
	}
	objects := map[string][]byte{
		prefix + sample.Folder + "/000.zip":            part,
		prefix + sample.Folder + "/README.txt":         []byte("not a part"),
		prefix + "not_a_log/000.zip":                   []byte("folder not matched by ct_*"),
		"outside-prefix/" + sample.Folder + "/001.zip": []byte("outside the prefix"),
	}
	for key, b := range objects {
		if _, err := client.PutObject(ctx, bucket, key, bytes.NewReader(b), int64(len(b)), minio.PutObjectOptions{}); err != nil {
			return fmt.Errorf("put %s: %w", key, err)
		}
		fmt.Printf("uploaded s3://%s/%s (%d bytes)\n", bucket, key, len(b))
	}
	return nil
}
