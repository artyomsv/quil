//go:build s3

// These tests need a real S3 server; the "s3" CI job starts one. What the fake
// server of s3_test.go cannot show is how a server answers the conditions.

package objstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// The job starts its server with these.
const (
	serverAccess = "CANARY-access"
	serverSecret = "CANARY-secret-key"
)

// realConfig names a new bucket on the server. Without a server it fails: a
// skip would leave the job green with nothing tested.
func realConfig(t *testing.T) Config {
	t.Helper()
	endpoint := os.Getenv("QUIL_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Fatal("QUIL_TEST_S3_ENDPOINT is not set")
	}
	host, ok := strings.CutPrefix(endpoint, "http://")
	if !ok {
		t.Fatalf("QUIL_TEST_S3_ENDPOINT %q must start with http://", endpoint)
	}
	client, err := minio.New(host, &minio.Options{
		Creds: credentials.NewStaticV4(serverAccess, serverSecret, ""), Region: "us-east-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	bucket := fmt.Sprintf("test-%d", time.Now().UnixNano())
	if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{Region: "us-east-1"}); err != nil {
		t.Fatal(err)
	}
	// No Region: the server is asked, as for a user who gives none.
	return Config{
		Endpoint: endpoint, Bucket: bucket, Prefix: "pre/",
		AccessKey: serverAccess, SecretKey: serverSecret,
	}
}

func openReal(t *testing.T, c Config) Store {
	t.Helper()
	s, err := OpenS3(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestS3Real_Contract(t *testing.T) {
	testStore(t, openReal(t, realConfig(t)))
}

func TestS3Real_ServerTime(t *testing.T) {
	s := openReal(t, realConfig(t))
	_, at, err := s.Put(context.Background(), "n", []byte("x"), Cond{})
	if err != nil {
		t.Fatal(err)
	}
	// Server and test run on one machine; Date has whole seconds.
	if d := time.Since(at); d < -time.Minute || d > time.Minute {
		t.Fatalf("server time %v is %v from here", at, d)
	}
}

func TestS3Real_Refusals(t *testing.T) {
	good := realConfig(t)
	for name, c := range map[string]struct {
		change func(*Config)
		want   error
	}{
		"wrong secret":      {func(c *Config) { c.SecretKey = "CANARY-wrong-secret" }, ErrDenied},
		"unknown key":       {func(c *Config) { c.AccessKey = "CANARY-nobody" }, ErrDenied},
		"missing bucket":    {func(c *Config) { c.Bucket = "test-no-such-bucket" }, ErrNoBucket},
		"missing, regioned": {func(c *Config) { c.Bucket, c.Region = "test-no-such-bucket", "us-east-1" }, ErrNoBucket},
	} {
		cfg := good
		c.change(&cfg)
		s := openReal(t, cfg)
		if err := put(s); !errors.Is(err, c.want) {
			t.Errorf("%s, put: %v, want %v", name, err, c.want)
		}
		if err := list(s); !errors.Is(err, c.want) {
			t.Errorf("%s, list: %v, want %v", name, err, c.want)
		}
	}
}

func TestS3Real_Probe(t *testing.T) {
	s := openReal(t, realConfig(t))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := Probe(ctx, s); err != nil {
		t.Fatal(err)
	}
	err := s.List(ctx, "v1/probe/", func(o Object) error { return fmt.Errorf("%s left behind", o.Name) })
	if err != nil {
		t.Fatal(err)
	}
}
