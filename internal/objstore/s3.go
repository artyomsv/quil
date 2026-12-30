package objstore

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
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
	// baseTimeout is what a call gets before any byte of data counts.
	baseTimeout = 30 * time.Second
	// bytesPerSecond is the slowest transfer a timeout still allows for.
	bytesPerSecond = 100 << 10
	// maxTransferSeconds keeps a huge max from overflowing a Duration.
	maxTransferSeconds = 24 * 60 * 60
)

func transferTimeout(base time.Duration, size int64) time.Duration {
	return base + time.Duration(min(size/bytesPerSecond, maxTransferSeconds))*time.Second
}

type s3Store struct {
	// once makes one attempt per call, for writes: a hidden retry of a
	// conditional write that had already succeeded is refused, and looks like a
	// lost race.
	once *minio.Client
	// retrying keeps the library's retries, for reads.
	retrying *minio.Client
	// conns is the transport both send through. A test gives it its server's
	// certificate.
	conns *http.Transport

	timeout              time.Duration // baseTimeout; tests shorten it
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
	next, err := newTransport(secure)
	if err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	s := &s3Store{conns: next, timeout: baseTimeout, bucket: c.Bucket, prefix: c.Prefix, accessKey: c.AccessKey, secretKey: c.SecretKey}
	client := func(attempts int) (*minio.Client, error) {
		return minio.New(u.Host, &minio.Options{
			Creds:      credentials.NewStaticV4(c.AccessKey, c.SecretKey, ""),
			Secure:     secure,
			Region:     c.Region,
			Transport:  transport{next},
			MaxRetries: attempts, // 0 is the library's default
		})
	}
	if s.once, err = client(1); err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	if s.retrying, err = client(0); err != nil {
		return nil, fmt.Errorf("open s3: %w", err)
	}
	return s, nil
}

// callKey carries a *callState in a request's context.
type callKey struct{}

// callState is what the transport learns about, or remembers for, one call.
type callState struct {
	serverTime time.Time
	tokens     map[string]bool // continuation tokens of a listing so far
}

// maxAnswer bounds a listing page and a bucket's location. A full page of 1,000
// names is far below it.
const maxAnswer = 16 << 20

// transport sees each answer before the library does. It notes the Date header,
// which the library's PutObject does not return, and it refuses answers the
// library would take for success: any XML document for an empty listing, any
// web page for the region us-east-1, a part of an object for the whole, and any
// 200 or 202 for a delete.
type transport struct{ next http.RoundTripper }

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	state, _ := r.Context().Value(callKey{}).(*callState)
	if state != nil {
		// A missing or unreadable header gives the zero time.
		state.serverTime, _ = http.ParseTime(resp.Header.Get("Date"))
	}
	if resp.StatusCode/100 != 2 {
		return resp, nil // the library reports these
	}
	query := r.URL.Query()
	listing := r.Method == http.MethodGet && query.Has("prefix")
	location := r.Method == http.MethodGet && query.Has("location")
	switch {
	case r.Method == http.MethodDelete:
		return checkDelete(resp)
	// Each GET asks for the whole of something: a 206 is a part passed off as it.
	case r.Method == http.MethodGet && resp.StatusCode != http.StatusOK:
		resp.Body.Close()
		return notS3(resp), nil
	case listing || location:
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if len(body) > maxAnswer || listing && !isListing(body, state) || location && !isLocation(body) {
			return notS3(resp), nil
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
	}
	return resp, nil
}

// isListing also refuses a continuation token seen before in this listing,
// which would go round for ever.
func isListing(body []byte, state *callState) bool {
	var page struct {
		XMLName               xml.Name
		IsTruncated           bool
		NextContinuationToken string
	}
	if xml.Unmarshal(body, &page) != nil || page.XMLName.Local != "ListBucketResult" {
		return false
	}
	if state != nil && page.IsTruncated && page.NextContinuationToken != "" {
		if state.tokens[page.NextContinuationToken] {
			return false
		}
		if state.tokens == nil {
			state.tokens = make(map[string]bool)
		}
		state.tokens[page.NextContinuationToken] = true
	}
	return true
}

// isLocation: the library reads the text of any root element as the region, so
// a web page would be cached as us-east-1. For that region S3 itself answers an
// empty LocationConstraint.
func isLocation(body []byte) bool {
	var answer struct{ XMLName xml.Name }
	return xml.Unmarshal(body, &answer) == nil && answer.XMLName.Local == "LocationConstraint"
}

// checkDelete lets through 204, and 200 with nothing in it, which the library
// accepts only as 204.
func checkDelete(resp *http.Response) (*http.Response, error) {
	if resp.StatusCode == http.StatusNoContent {
		return resp, nil
	}
	n, err := io.ReadFull(resp.Body, make([]byte, 1))
	if resp.StatusCode != http.StatusOK || n != 0 {
		resp.Body.Close()
		return notS3(resp), nil
	}
	if err != io.EOF {
		resp.Body.Close()
		return nil, err
	}
	resp.StatusCode = http.StatusNoContent
	return resp, nil
}

// notS3 replaces an answer with an S3 error that the library does not retry.
func notS3(resp *http.Response) *http.Response {
	const body = "<Error><Code>NotAnS3Answer</Code></Error>"
	replaced := *resp
	replaced.StatusCode, replaced.Status = http.StatusBadRequest, "400 Bad Request"
	replaced.Header = http.Header{}
	replaced.ContentLength = int64(len(body))
	replaced.Body = io.NopCloser(strings.NewReader(body))
	return &replaced
}

// newTransport is the library's transport: it checks the certificate and
// requires TLS 1.2. It takes a proxy from the environment for https only: for
// http Go would send the request itself, made for a private address, to the
// proxy.
func newTransport(secure bool) (*http.Transport, error) {
	t, err := minio.DefaultTransport(secure)
	if err == nil && !secure {
		t.Proxy = nil
	}
	return t, err
}

func (s *s3Store) Put(ctx context.Context, name string, data []byte, c Cond) (string, time.Time, error) {
	var state callState
	call, cancel := context.WithTimeout(
		context.WithValue(ctx, callKey{}, &state), transferTimeout(s.timeout, int64(len(data))))
	defer cancel()

	// One request with a known size: a multipart upload takes no condition.
	opts := minio.PutObjectOptions{DisableMultipart: true}
	if c.IfMatch != "" {
		opts.SetMatchETag(c.IfMatch) // adds the quotes
	}
	if c.IfNoneMatch {
		opts.SetMatchETagExcept("*")
	}
	info, err := s.once.PutObject(call, s.bucket, s.prefix+name, bytes.NewReader(data), int64(len(data)), opts)
	if err != nil {
		return "", time.Time{}, s.wrap(ctx, "put", err)
	}
	if err := checkETag(info.ETag); err != nil {
		return "", time.Time{}, fmt.Errorf("s3 put: %w", err)
	}
	return info.ETag, state.serverTime, nil
}

// checkETag refuses an ETag that a later IfMatch could not use.
func checkETag(etag string) error {
	switch {
	case etag == "":
		// An empty IfMatch would overwrite without any condition.
		return fmt.Errorf("%w (the answer had no ETag)", ErrUnavailable)
	case strings.HasPrefix(etag, "W/"):
		return fmt.Errorf("%w (the storage gives weak ETags, which no later write can match)", ErrUnsupported)
	}
	return nil
}

func (s *s3Store) Get(ctx context.Context, name string, max int64) ([]byte, Object, error) {
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	// The size is unknown until the answer, so the deadline moves then.
	timer := time.AfterFunc(s.timeout, cancel)
	defer timer.Stop()

	body, info, _, err := minio.Core{Client: s.retrying}.GetObject(call, s.bucket, s.prefix+name, minio.GetObjectOptions{})
	if err != nil {
		return nil, Object{}, s.wrap(ctx, "get", err)
	}
	defer body.Close()
	if err := checkETag(info.ETag); err != nil {
		return nil, Object{}, fmt.Errorf("s3 get: %w", err)
	}
	size := info.Size
	if size < 0 || size > max {
		size = max
	}
	timer.Reset(transferTimeout(s.timeout, size))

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

var _ connOpener = (*s3Store)(nil)

// openConns leaves n connections idle for the next calls; both clients share the
// pool. n calls of Get would not do it: a request that waits for its dial takes
// a connection another has finished with, and the dialed one is ready too late.
// So each answer is left unread, which keeps its connection busy, until all n
// are here. HTTP/2 would put them on one connection, but the transport has a
// TLS config and a dialer of its own, so it speaks HTTP/1.1.
// A server that answers `Connection: close` keeps none, so overlap is then
// likely and not certain; one that allows fewer than n connections ends as
// ErrUnavailable.
func (s *s3Store) openConns(ctx context.Context, name string, n int) error {
	call, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	bodies := make([]io.ReadCloser, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					errs[i] = panicError(r)
				}
			}()
			bodies[i], _, _, errs[i] = minio.Core{Client: s.retrying}.GetObject(call, s.bucket, s.prefix+name, minio.GetObjectOptions{})
		}()
	}
	wg.Wait()
	for i, body := range bodies {
		if errs[i] != nil {
			continue
		}
		// Only a body read to its end gives its connection back to the pool.
		_, errs[i] = io.Copy(io.Discard, body)
		body.Close()
	}
	// First, and not wrapped: wrap would call it unavailable.
	for _, err := range errs {
		if errors.Is(err, errPanic) {
			return err
		}
	}
	for _, err := range errs {
		if err != nil {
			return s.wrap(ctx, "get", err)
		}
	}
	return nil
}

func (s *s3Store) List(ctx context.Context, prefix string, each func(Object) error) error {
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	// The timeout is for the server's silence, not for each's work.
	timer := time.AfterFunc(s.timeout, cancel)
	defer timer.Stop()

	// The transport remembers the continuation tokens of this listing.
	call = context.WithValue(call, callKey{}, &callState{})
	// A server that repeats itself would be listed for ever. The order of the
	// names cannot show that: not every storage lists them sorted.
	listed := make(map[string]bool)
	opts := minio.ListObjectsOptions{Prefix: s.prefix + prefix, Recursive: true}
	for o := range s.retrying.ListObjectsIter(call, s.bucket, opts) {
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
		if listed[name] {
			return fmt.Errorf("s3 list: %w (the server listed a name twice)", ErrUnavailable)
		}
		listed[name] = true
		if err := each(Object{Name: name, ETag: o.ETag, Size: o.Size, Modified: o.LastModified}); err != nil {
			return err
		}
		timer.Reset(s.timeout)
	}
	// The library ends a cancelled listing without an error, which would pass
	// for a complete one.
	if err := call.Err(); err != nil {
		return s.wrap(ctx, "list", err)
	}
	return nil
}

func (s *s3Store) Delete(ctx context.Context, name string) error {
	call, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	err := s.once.RemoveObject(call, s.bucket, s.prefix+name, minio.RemoveObjectOptions{})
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
	kind, code := ErrUnavailable, answer.Code
	switch answer.Code {
	case "NoSuchKey":
		kind = ErrNotFound
	case "NoSuchBucket":
		kind = ErrNoBucket
		// The library also gives this code to a 404 without an S3 error document,
		// for a request that names no object: with no region configured, that is
		// the first request, and a web server answers it so.
		if answer.XMLName.Local == "" {
			kind, code = ErrNotS3, ""
		}
	// The library corrects the region by itself only when it is not configured
	// and the answer names the right one, and then only for a later request.
	case "AuthorizationHeaderMalformed", "InvalidRegion", "PermanentRedirect":
		kind = ErrRegion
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
		case http.StatusUnauthorized, http.StatusForbidden:
			kind = ErrDenied
		case http.StatusNotImplemented:
			kind = ErrUnsupported
		case http.StatusBadRequest:
			// How storages without a header's feature say so.
			switch answer.Code {
			case "NotImplemented", "InvalidArgument", "InvalidRequest":
				kind = ErrUnsupported
			}
		}
	}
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
