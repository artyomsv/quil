package objstore

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"
)

// Config names a bucket and the key that may use it.
type Config struct {
	Endpoint  string // https://host[:port], or http:// on a private network
	Region    string // empty asks the server
	Bucket    string
	Prefix    string // put in front of every name, verbatim
	AccessKey string
	SecretKey string
}

const (
	baseTimeout = 30 * time.Second
	// bytesPerSecond is the slowest transfer a timeout still allows for.
	bytesPerSecond = 100 << 10
)

func transferTimeout(size int64) time.Duration {
	return baseTimeout + time.Duration(size/bytesPerSecond)*time.Second
}

type s3Store struct {
	// write makes one attempt per call: a hidden retry of a conditional write
	// that had already succeeded is refused, and looks like a lost race.
	write *minio.Client
	// read keeps the library's retries, for calls that are safe to repeat.
	read *minio.Client

	bucket, prefix       string
	accessKey, secretKey string
}

// CheckEndpoint accepts https anywhere, and http only to this computer or a
// private address, with a warning to show. Its errors do not repeat raw,
// which may hold a password.
func CheckEndpoint(raw string) (warning string, err error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "", errors.New("the endpoint is not a URL")
	case u.Scheme != "https" && u.Scheme != "http":
		return "", errors.New("the endpoint must start with https:// or http://")
	case u.Hostname() == "":
		return "", errors.New("the endpoint has no host")
	case u.User != nil:
		return "", errors.New("the endpoint must not hold a user name or password")
	case u.Path != "" && u.Path != "/":
		return "", errors.New("the endpoint must not have a path")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return "", errors.New("the endpoint must not have a query or a fragment")
	case u.Scheme == "https":
		return "", nil
	}
	// A host name can resolve anywhere, so only localhost is taken by name.
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback() && !ip.IsPrivate()) {
		return "", errors.New("http:// is allowed only for localhost and private addresses; use https://")
	}
	return "the connection to the storage is not encrypted", nil
}

// OpenS3 returns the Store for a bucket. It does not contact the server.
func OpenS3(c Config) (Store, error) {
	if _, err := CheckEndpoint(c.Endpoint); err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil {
		return nil, errors.New("open s3: the endpoint is not a URL")
	}
	if err := s3utils.CheckValidBucketName(c.Bucket); err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		// The library would send unsigned requests.
		return nil, errors.New("open s3: the access key and the secret key are both needed")
	}
	secure := u.Scheme == "https"
	// The library's transport uses the proxy from the environment, checks the
	// certificate and requires TLS 1.2.
	transport, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	s := &s3Store{bucket: c.Bucket, prefix: c.Prefix, accessKey: c.AccessKey, secretKey: c.SecretKey}
	client := func(attempts int) (*minio.Client, error) {
		return minio.New(u.Host, &minio.Options{
			Creds:      credentials.NewStaticV4(c.AccessKey, c.SecretKey, ""),
			Secure:     secure,
			Region:     c.Region,
			Transport:  dateRecorder{transport},
			MaxRetries: attempts, // 0 is the library's default
		})
	}
	if s.write, err = client(1); err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	if s.read, err = client(0); err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	return s, nil
}

// serverTimeKey carries a *time.Time in a request's context.
type serverTimeKey struct{}

// dateRecorder notes the Date header of an answer for the call that asked. The
// library's PutObject does not return response headers.
type dateRecorder struct{ next http.RoundTripper }

func (d dateRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := d.next.RoundTrip(r)
	if at, ok := r.Context().Value(serverTimeKey{}).(*time.Time); ok && resp != nil {
		// A missing or unreadable header gives the zero time.
		*at, _ = http.ParseTime(resp.Header.Get("Date"))
	}
	return resp, err
}

func (s *s3Store) Put(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
	var serverTime time.Time
	call, cancel := context.WithTimeout(
		context.WithValue(ctx, serverTimeKey{}, &serverTime), transferTimeout(int64(len(data))))
	defer cancel()

	// One request with a known size: a multipart upload takes no condition.
	opts := minio.PutObjectOptions{DisableMultipart: true}
	if c.IfMatch != "" {
		opts.SetMatchETag(c.IfMatch) // adds the quotes
	}
	if c.IfNoneMatch {
		opts.SetMatchETagExcept("*")
	}
	info, err := s.write.PutObject(call, s.bucket, s.prefix+name, bytes.NewReader(data), int64(len(data)), opts)
	if err != nil {
		return "", time.Time{}, s.wrap(ctx, "put", err)
	}
	if info.ETag == "" {
		// An empty IfMatch later would overwrite without any condition.
		return "", time.Time{}, fmt.Errorf("s3 put: %w (the answer had no ETag)", ErrUnavailable)
	}
	return info.ETag, serverTime, nil
}

func (s *s3Store) Get(ctx context.Context, name string, max int64) ([]byte, Object, error) {
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	// The size is unknown until the answer, so the deadline moves then.
	timer := time.AfterFunc(baseTimeout, cancel)
	defer timer.Stop()

	body, info, _, err := minio.Core{Client: s.read}.GetObject(call, s.bucket, s.prefix+name, minio.GetObjectOptions{})
	if err != nil {
		return nil, Object{}, s.wrap(ctx, "get", err)
	}
	defer body.Close()
	if info.ETag == "" {
		return nil, Object{}, fmt.Errorf("s3 get: %w (the answer had no ETag)", ErrUnavailable)
	}
	size := info.Size
	if size < 0 || size > max {
		size = max
	}
	timer.Reset(transferTimeout(size))

	// One byte over max shows a larger object, whatever size was announced.
	limit := max
	if limit < math.MaxInt64 {
		limit++
	}
	data, err := io.ReadAll(io.LimitReader(body, limit))
	if err != nil {
		return nil, Object{}, s.wrap(ctx, "get", err)
	}
	if int64(len(data)) > max {
		return nil, Object{}, fmt.Errorf("s3 get: %w", ErrTooLarge)
	}
	return data, Object{Name: name, ETag: info.ETag, Size: int64(len(data)), Modified: info.LastModified}, nil
}

func (s *s3Store) List(ctx context.Context, prefix string, each func(Object) error) error {
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	// The timeout is for the server's silence, not for each's work.
	timer := time.AfterFunc(baseTimeout, cancel)
	defer timer.Stop()

	opts := minio.ListObjectsOptions{Prefix: s.prefix + prefix, Recursive: true}
	for o := range s.read.ListObjectsIter(call, s.bucket, opts) {
		timer.Stop()
		if o.Err != nil {
			return s.wrap(ctx, "list", o.Err)
		}
		if err := ctx.Err(); err != nil {
			return s.wrap(ctx, "list", err)
		}
		name, ok := strings.CutPrefix(o.Key, s.prefix)
		if !ok {
			return fmt.Errorf("s3 list: %w (the server listed a name outside the prefix)", ErrUnavailable)
		}
		if err := each(Object{Name: name, ETag: o.ETag, Size: o.Size, Modified: o.LastModified}); err != nil {
			return err
		}
		timer.Reset(baseTimeout)
	}
	// The library ends a cancelled listing without an error, which would pass
	// for a complete one.
	if err := call.Err(); err != nil {
		return s.wrap(ctx, "list", err)
	}
	return nil
}

func (s *s3Store) Delete(ctx context.Context, name string) error {
	call, cancel := context.WithTimeout(ctx, baseTimeout)
	defer cancel()
	err := s.read.RemoveObject(call, s.bucket, s.prefix+name, minio.RemoveObjectOptions{})
	if err == nil {
		return nil
	}
	if err = s.wrap(ctx, "delete", err); errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

var plainCode = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// wrap turns a library error into one of the package's. The result names the
// operation and the S3 code and nothing else from the answer or the request: a
// server's message, and a URL, can repeat a key.
func (s *s3Store) wrap(ctx context.Context, op string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("s3 %s: %w", op, ctxErr)
	}
	var answer minio.ErrorResponse
	if !errors.As(err, &answer) {
		return fmt.Errorf("s3 %s: %w (%s)", op, ErrUnavailable, transportCause(err))
	}
	kind := ErrUnavailable
	switch answer.Code {
	case "NoSuchKey":
		kind = ErrNotFound
	case "NoSuchBucket":
		kind = ErrNoBucket
	case "PreconditionFailed", "ConditionalRequestConflict":
		kind = ErrPrecondition
	case "RequestTimeTooSkewed":
		kind = ErrClock
	case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch":
		kind = ErrDenied
	default:
		switch answer.StatusCode {
		case http.StatusPreconditionFailed:
			kind = ErrPrecondition
		case http.StatusForbidden:
			kind = ErrDenied
		}
	}
	code := answer.Code
	if !plainCode.MatchString(code) || strings.Contains(code, s.accessKey) || strings.Contains(code, s.secretKey) {
		code = fmt.Sprintf("HTTP %d", answer.StatusCode)
	}
	return fmt.Errorf("s3 %s: %w (%s)", op, kind, code)
}

// transportCause says why no answer came, from the error types that hold
// addresses and certificates only.
func transportCause(err error) string {
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return "the server's certificate was not accepted"
	}
	var network *net.OpError
	if errors.As(err, &network) {
		return network.Error()
	}
	return "no complete answer from the server"
}
