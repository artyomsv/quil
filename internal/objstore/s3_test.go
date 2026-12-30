package objstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testAccess = "CANARY-access"
	testSecret = "CANARY-secret"
	testBucket = "test-bucket"
)

// fakeServer drains each request body first, so the client always gets the
// handler's answer rather than a broken pipe.
func fakeServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func openAt(t *testing.T, endpoint, prefix string) Store {
	t.Helper()
	s, err := OpenS3(Config{
		Endpoint: endpoint, Region: "us-east-1", Bucket: testBucket, Prefix: prefix,
		AccessKey: testAccess, SecretKey: testSecret,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func answerError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, message)
}

func answerObject(w http.ResponseWriter) {
	w.Header().Set("ETag", `"abc"`)
	w.Header().Set("Last-Modified", "Thu, 01 Jan 1970 00:00:00 GMT")
}

func put(s Store) error {
	_, _, err := s.Put(context.Background(), "n", []byte("x"), Cond{IfNoneMatch: true})
	return err
}

func get(s Store) error {
	_, _, err := s.Get(context.Background(), "n", 10)
	return err
}

func list(s Store) error {
	return s.List(context.Background(), "", func(Object) error { return nil })
}

func del(s Store) error { return s.Delete(context.Background(), "n") }

func TestS3_ErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		op     func(Store) error
		status int
		code   string
		want   error
	}{
		{"precondition", put, 412, "PreconditionFailed", ErrPrecondition},
		{"precondition without a known code", put, 412, "SomethingElse", ErrPrecondition},
		{"conflict", put, 409, "ConditionalRequestConflict", ErrPrecondition},
		{"other conflict", put, 409, "OperationAborted", ErrUnavailable},
		{"denied", put, 403, "AccessDenied", ErrDenied},
		{"unauthorized", put, 401, "SomethingElse", ErrDenied},
		{"unknown access key", put, 403, "InvalidAccessKeyId", ErrDenied},
		{"clock", put, 403, "RequestTimeTooSkewed", ErrClock},
		{"no bucket on put", put, 404, "NoSuchBucket", ErrNoBucket},
		{"no bucket on get", get, 404, "NoSuchBucket", ErrNoBucket},
		{"no bucket on list", list, 404, "NoSuchBucket", ErrNoBucket},
		{"no bucket on delete", del, 404, "NoSuchBucket", ErrNoBucket},
		{"no object", get, 404, "NoSuchKey", ErrNotFound},
		{"malformed authorization", put, 400, "AuthorizationHeaderMalformed", ErrRegion},
		{"invalid region", put, 400, "InvalidRegion", ErrRegion},
		{"other region's address", put, 301, "PermanentRedirect", ErrRegion},
		{"other region's address on get", get, 301, "PermanentRedirect", ErrRegion},
		{"other region's address on list", list, 301, "PermanentRedirect", ErrRegion},
		{"redirect of a new bucket", put, 307, "TemporaryRedirect", ErrUnavailable},
		{"unavailable", put, 503, "SlowDown", ErrUnavailable},
		{"unavailable delete", del, 503, "SlowDown", ErrUnavailable},
		{"not implemented", put, 501, "NotImplemented", ErrUnsupported},
		{"501 with another code", put, 501, "SomethingElse", ErrUnsupported},
		{"400 not implemented", put, 400, "NotImplemented", ErrUnsupported},
		{"invalid argument", put, 400, "InvalidArgument", ErrUnsupported},
		{"invalid request", put, 400, "InvalidRequest", ErrUnsupported},
		{"another bad request", put, 400, "SomethingElse", ErrUnavailable},
		{"that code at another status", put, 409, "InvalidArgument", ErrUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				answerError(w, c.status, c.code, "refused")
			})
			err := c.op(openAt(t, srv.URL, ""))
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			// A retried conditional write could report its own success as a
			// lost race.
			if n := requests.Load(); n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
		})
	}

	t.Run("delete of a missing object", func(t *testing.T) {
		srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
			answerError(w, 404, "NoSuchKey", "gone")
		})
		if err := del(openAt(t, srv.URL, "")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("closed connection", func(t *testing.T) {
		var requests atomic.Int32
		srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		})
		err := put(openAt(t, srv.URL, ""))
		if !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrPrecondition) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
		if n := requests.Load(); n != 1 {
			t.Errorf("%d requests, want 1", n)
		}
	})

	t.Run("certificate not trusted", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			answerObject(w)
		}))
		t.Cleanup(srv.Close)
		if err := put(openAt(t, srv.URL, "")); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
	})

	t.Run("answer without an ETag", func(t *testing.T) {
		srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Last-Modified", "Thu, 01 Jan 1970 00:00:00 GMT")
		})
		s := openAt(t, srv.URL, "")
		if err := put(s); !errors.Is(err, ErrUnavailable) {
			t.Errorf("put: %v, want ErrUnavailable", err)
		}
		if err := get(s); !errors.Is(err, ErrUnavailable) {
			t.Errorf("get: %v, want ErrUnavailable", err)
		}
	})
}

func TestS3_CancelledPutIsNotARefusal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	srv := fakeServer(t, func(http.ResponseWriter, *http.Request) {
		cancel() // the request arrived; its answer never will
		<-release
	})
	t.Cleanup(func() { close(release) }) // runs before srv.Close
	_, _, err := openAt(t, srv.URL, "").Put(ctx, "n", []byte("x"), Cond{IfNoneMatch: true})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrPrecondition) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestS3_ErrorsHideSecrets(t *testing.T) {
	leak := testAccess + " " + testSecret
	handlers := map[string]http.HandlerFunc{
		"in the message": func(w http.ResponseWriter, _ *http.Request) {
			answerError(w, 403, "AccessDenied", leak)
		},
		"as the code": func(w http.ResponseWriter, _ *http.Request) {
			answerError(w, 400, testSecret, leak)
		},
		"in a body that is not XML": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(400)
			fmt.Fprint(w, leak)
		},
		"in the error headers": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("x-minio-error-code", testAccess)
			w.Header().Set("x-minio-error-desc", leak)
			w.WriteHeader(400)
		},
	}
	for name, h := range handlers {
		for opName, op := range map[string]func(Store) error{"put": put, "get": get, "list": list, "delete": del} {
			t.Run(name+"/"+opName, func(t *testing.T) {
				err := op(openAt(t, fakeServer(t, h).URL, ""))
				if err == nil {
					t.Fatal("no error")
				}
				if msg := err.Error(); strings.Contains(msg, testAccess) || strings.Contains(msg, testSecret) {
					t.Fatalf("the error holds a key: %s", msg)
				}
			})
		}
	}

	// A real key has no hyphen, so it can look like an S3 code.
	t.Run("a key that looks like a code", func(t *testing.T) {
		const secret = "CANARYSECRET"
		srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
			answerError(w, 400, secret, "")
		})
		s, err := OpenS3(Config{
			Endpoint: srv.URL, Region: "us-east-1", Bucket: testBucket,
			AccessKey: testAccess, SecretKey: secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := put(s); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatalf("the error holds the key: %v", err)
		}
	})
}

func TestS3_NoRedirectToOtherHost(t *testing.T) {
	var reached atomic.Int32
	other := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		answerObject(w)
	})
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	s := openAt(t, srv.URL, "")
	for name, op := range map[string]func(Store) error{"put": put, "get": get} {
		if err := op(s); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %v, want ErrUnavailable", name, err)
		}
	}
	if n := reached.Load(); n != 0 {
		t.Fatalf("%d requests followed the redirect", n)
	}
}

func TestS3_ConditionsAndETags(t *testing.T) {
	var got http.Header
	var path string
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		got, path = r.Header.Clone(), r.URL.Path
		answerObject(w)
	})
	// An IP address and localhost both need path style: there is no
	// bucket.localhost or bucket.127.0.0.1 to connect to.
	for _, endpoint := range []string{srv.URL, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)} {
		s := openAt(t, endpoint, "pre/")
		etag, _, err := s.Put(context.Background(), "v1/heads/x", []byte("x"), Cond{IfMatch: "abc"})
		if err != nil || etag != "abc" {
			t.Fatalf("%s: etag %q, err %v", endpoint, etag, err)
		}
		if path != "/"+testBucket+"/pre/v1/heads/x" {
			t.Errorf("%s: path %q", endpoint, path)
		}
		if got.Get("If-Match") != `"abc"` || got.Get("If-None-Match") != "" {
			t.Errorf("IfMatch sent %q / %q", got.Get("If-Match"), got.Get("If-None-Match"))
		}
		if err := put(s); err != nil {
			t.Fatal(err)
		}
		if got.Get("If-None-Match") != "*" || got.Get("If-Match") != "" {
			t.Errorf("IfNoneMatch sent %q / %q", got.Get("If-None-Match"), got.Get("If-Match"))
		}
	}
}

func TestS3_ServerTime(t *testing.T) {
	dates := map[string]string{
		"one":    "Fri, 02 Jan 1970 00:00:00 GMT",
		"two":    "Sat, 03 Jan 1970 00:00:00 GMT",
		"broken": "yesterday",
		"none":   "",
	}
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if date := dates[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]; date != "" {
			w.Header().Set("Date", date)
		} else {
			w.Header()["Date"] = nil // stops net/http adding its own
		}
		answerObject(w)
	})
	s := openAt(t, srv.URL, "")
	var wg sync.WaitGroup
	for range 20 {
		for name, date := range dates {
			wg.Add(1)
			go func() {
				defer wg.Done()
				want, _ := http.ParseTime(date) // zero for "broken" and "none"
				_, at, err := s.Put(context.Background(), name, []byte("x"), Cond{})
				if err != nil || !at.Equal(want) {
					t.Errorf("%s: time %v, want %v, err %v", name, at, want, err)
				}
			}()
		}
	}
	wg.Wait()
}

func TestS3_GetStopsAtMax(t *testing.T) {
	// No Content-Length, and no end: only a read that stops at max returns.
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		answerObject(w)
		chunk := []byte(strings.Repeat("x", 4096))
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	start := time.Now()
	data, _, err := openAt(t, srv.URL, "").Get(context.Background(), "n", 10)
	if !errors.Is(err, ErrTooLarge) || data != nil {
		t.Fatalf("got %d bytes, %v; want ErrTooLarge", len(data), err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("Get read on after max")
	}
}

func TestS3_GetCutShortIsUnavailable(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		answerObject(w)
		w.Header().Set("Content-Length", "100")
		fmt.Fprint(w, "half")
	})
	data, _, err := openAt(t, srv.URL, "").Get(context.Background(), "n", 1000)
	if !errors.Is(err, ErrUnavailable) || data != nil {
		t.Fatalf("got %q, %v; want ErrUnavailable", data, err)
	}
}

func TestS3_ListAddsAndRemovesPrefix(t *testing.T) {
	var asked, key string
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("prefix")
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%s</Key>`+
			`<ETag>"abc"</ETag><Size>3</Size><LastModified>1970-01-01T00:00:00Z</LastModified>`+
			`</Contents></ListBucketResult>`, key)
	})
	s := openAt(t, srv.URL, "pre/")

	key = "pre/v1/heads/x"
	var got []Object
	err := s.List(context.Background(), "v1/heads/", func(o Object) error {
		got = append(got, o)
		return nil
	})
	if err != nil || asked != "pre/v1/heads/" {
		t.Fatalf("asked for %q, err %v", asked, err)
	}
	if len(got) != 1 || got[0].Name != "v1/heads/x" || got[0].ETag != "abc" || got[0].Size != 3 {
		t.Fatalf("listed %+v", got)
	}

	key = "elsewhere/x"
	if err := list(s); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("a name outside the prefix: %v, want ErrUnavailable", err)
	}
}

func TestTransferTimeout(t *testing.T) {
	for size, want := range map[int64]time.Duration{
		0:               30 * time.Second,
		100<<10 - 1:     30 * time.Second,
		100 << 10:       31 * time.Second,
		100 * 100 << 10: 130 * time.Second,
		math.MaxInt64:   30*time.Second + 24*time.Hour,
	} {
		if got := transferTimeout(baseTimeout, size); got != want {
			t.Errorf("transferTimeout(%d) = %v, want %v", size, got, want)
		}
	}
}

func TestCheckEndpoint(t *testing.T) {
	cases := []struct {
		raw        string
		ok, warned bool
	}{
		{"https://x", true, false},
		{"https://x:9000/", true, false},
		{"http://127.0.0.1:9000", true, true},
		{"http://[::1]:9000", true, true},
		{"http://localhost:9000", true, true},
		{"http://192.168.1.5", true, true},
		{"http://10.0.0.1", true, true},
		{"http://example.com", false, false},
		{"http://8.8.8.8", false, false},
		{"ftp://x", false, false},
		{"x", false, false},
		{"", false, false},
		{"https://", false, false},
		{"https://:9000", false, false},
		{"https://CANARY-user:CANARY-pass@host", false, false},
		{"https://CANARY-user:CANARY-pass@host:bad", false, false},
		{"https://host/path", false, false},
		{"https://host?q=1", false, false},
		{"https://host?", false, false},
		{"https://host#f", false, false},
	}
	for _, c := range cases {
		warning, err := CheckEndpoint(c.raw)
		if (err == nil) != c.ok || (warning != "") != c.warned {
			t.Errorf("CheckEndpoint(%q) = %q, %v", c.raw, warning, err)
		}
		if err != nil && strings.Contains(err.Error(), "CANARY") {
			t.Errorf("CheckEndpoint repeats the input: %v", err)
		}
	}
}

func TestOpenS3_Refuses(t *testing.T) {
	good := Config{Endpoint: "https://x", Bucket: testBucket, AccessKey: testAccess, SecretKey: testSecret}
	if _, err := OpenS3(good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Config){
		"plain http":    func(c *Config) { c.Endpoint = "http://example.com" },
		"no bucket":     func(c *Config) { c.Bucket = "" },
		"no access key": func(c *Config) { c.AccessKey = "" },
		"no secret key": func(c *Config) { c.SecretKey = "" },
	} {
		c := good
		change(&c)
		if _, err := OpenS3(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// count wraps h and counts the requests it gets.
func count(n *atomic.Int32, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h(w, r)
	}
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

// Answers that a captive portal, a web server or a broken gateway gives. None
// may pass for success, or panic.
func TestS3_AnswerThatIsNotS3(t *testing.T) {
	const (
		page    = `<html></html>`
		refusal = `<Error><Code>AccessDenied</Code></Error>`
		listing = `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`
	)
	cases := []struct {
		name   string
		op     func(Store) error
		status int
		body   string
	}{
		{"get 202 page", get, 202, page},
		{"get 206", get, 206, "part"},
		{"put 202 page", put, 202, page},
		{"put 202 empty", put, 202, ""},
		{"list 200 error", list, 200, refusal},
		{"list 200 page", list, 200, page},
		{"list 200 empty", list, 200, ""},
		{"list 202 page", list, 202, page},
		{"list 202 listing", list, 202, listing},
		{"delete 200 page", del, 200, page},
		{"delete 200 error", del, 200, refusal},
		{"delete 202", del, 202, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var requests atomic.Int32
			h := answer(c.status, c.body)
			srv := fakeServer(t, count(&requests, func(w http.ResponseWriter, r *http.Request) {
				answerObject(w)
				h(w, r)
			}))
			if err := c.op(openAt(t, srv.URL, "")); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}
			if n := requests.Load(); n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
		})
	}

	for name, c := range map[string]struct {
		op     func(Store) error
		status int
		body   string
	}{
		"delete 204":   {del, 204, ""},
		"delete 200":   {del, 200, ""},
		"list listing": {list, 200, listing},
	} {
		t.Run(name, func(t *testing.T) {
			srv := fakeServer(t, answer(c.status, c.body))
			if err := c.op(openAt(t, srv.URL, "")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The two usual mistakes in a set-up must not read as "use another provider".
func TestS3_ProbeNamesAWrongEndpointOrRegion(t *testing.T) {
	webServer := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, "<!DOCTYPE html><html><head><title>404</title></head><body><p>Not Found</body></html>")
	}
	// locationThen answers the question for the region with location.
	locationThen := func(location, other http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("location") {
				location(w, r)
				return
			}
			other(w, r)
		}
	}
	denied := answer(403, `<Error><Code>AccessDenied</Code></Error>`)
	malformed := answer(400, `<Error><Code>AuthorizationHeaderMalformed</Code><Region>test-region</Region></Error>`)
	moved := answer(301, `<Error><Code>PermanentRedirect</Code></Error>`)

	for name, c := range map[string]struct {
		region string
		h      http.HandlerFunc
		want   error
	}{
		"web server":                      {"us-east-1", webServer, ErrNotS3},
		"web server, no region":           {"", webServer, ErrNotS3},
		"wrong region":                    {"us-east-1", malformed, ErrRegion},
		"another region's address":        {"us-east-1", moved, ErrRegion},
		"no region, which cannot be read": {"", locationThen(denied, malformed), ErrRegion},
		"no region, another's address":    {"", moved, ErrRegion},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := OpenS3(Config{
				Endpoint: fakeServer(t, c.h).URL, Region: c.region, Bucket: testBucket,
				AccessKey: testAccess, SecretKey: testSecret,
			})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			err = Probe(ctx, s)
			var failed *ProbeError
			if !errors.As(err, &failed) || failed.Step != "write" {
				t.Fatalf("got %v, want a failure of the first write", err)
			}
			if !errors.Is(err, c.want) || errors.Is(err, ErrUnsuitable) || errors.Is(err, ErrNoBucket) {
				t.Errorf("got %v, want only %v", err, c.want)
			}
		})
	}
}

// With no region configured the server is asked for it.
func TestS3_BucketLocation(t *testing.T) {
	const (
		declaration = `<?xml version="1.0" encoding="UTF-8"?>`
		namespace   = ` xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`
	)
	for name, c := range map[string]struct {
		status int
		body   string
		ok     bool
	}{
		// us-east-1, as AWS and MinIO answer it.
		"the default region": {200, declaration + "<LocationConstraint" + namespace + "/>", true},
		"a named region":     {200, declaration + "<LocationConstraint" + namespace + ">eu-central-1</LocationConstraint>", true},
		"a web page":         {200, `<html></html>`, false},
		"nothing":            {200, "", false},
		"an error":           {200, `<Error><Code>AccessDenied</Code></Error>`, false},
		"a 202":              {202, "<LocationConstraint/>", false},
	} {
		t.Run(name, func(t *testing.T) {
			var writes atomic.Int32
			location := answer(c.status, c.body)
			srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Has("location") {
					location(w, r)
					return
				}
				writes.Add(1)
				answerObject(w)
			})
			s, err := OpenS3(Config{
				Endpoint: srv.URL, Bucket: testBucket, AccessKey: testAccess, SecretKey: testSecret,
			})
			if err != nil {
				t.Fatal(err)
			}
			err = put(s)
			switch {
			case c.ok && (err != nil || writes.Load() != 1):
				t.Fatalf("%d writes, %v", writes.Load(), err)
			case !c.ok && (!errors.Is(err, ErrUnavailable) || writes.Load() != 0):
				t.Fatalf("%d writes, %v; want ErrUnavailable", writes.Load(), err)
			}
		})
	}
}

// Both answers are valid XML, so only the size can refuse them.
func TestS3_AnswerTooLarge(t *testing.T) {
	padding := "<!--" + strings.Repeat("x", maxAnswer) + "-->"

	t.Run("listing", func(t *testing.T) {
		srv := fakeServer(t, answer(200,
			"<ListBucketResult>"+padding+"<IsTruncated>false</IsTruncated></ListBucketResult>"))
		if err := list(openAt(t, srv.URL, "")); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
	})

	t.Run("bucket location", func(t *testing.T) {
		location := answer(200, "<LocationConstraint>"+padding+"</LocationConstraint>")
		srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("location") {
				location(w, r)
				return
			}
			answerObject(w)
		})
		s, err := OpenS3(Config{
			Endpoint: srv.URL, Bucket: testBucket, AccessKey: testAccess, SecretKey: testSecret,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := put(s); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got %v, want ErrUnavailable", err)
		}
	})
}

// listPage is one page with at most one key; next names the following page.
func listPage(w http.ResponseWriter, key, next string) {
	contents := ""
	if key != "" {
		contents = "<Contents><Key>" + key + "</Key></Contents>"
	}
	fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%t</IsTruncated>"+
		"<NextContinuationToken>%s</NextContinuationToken>%s</ListBucketResult>",
		next != "", next, contents)
}

func TestS3_ListThatRepeatsItselfEnds(t *testing.T) {
	// Each gives the key and next token of the n-th page.
	for name, page := range map[string]func(n int32) (key, next string){
		"the same token":     func(int32) (string, string) { return "", "t" },
		"two tokens in turn": func(n int32) (string, string) { return "", fmt.Sprint("t", n%2) },
		"the same name":      func(n int32) (string, string) { return "k", fmt.Sprint("t", n) },
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
				n := requests.Add(1)
				key, next := page(n)
				if n > 20 {
					key, next = "", "" // ends a listing that was not stopped
				}
				listPage(w, key, next)
			})
			if err := list(openAt(t, srv.URL, "")); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}
			if n := requests.Load(); n > 3 {
				t.Errorf("%d requests", n)
			}
		})
	}
}

// Not every storage lists names in order: S3's directory buckets do not.
func TestS3_ListTakesAnyOrder(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("continuation-token") == "" {
			listPage(w, "b", "t")
			return
		}
		listPage(w, "a", "")
	})
	s := openAt(t, srv.URL, "")
	// Twice: what one listing saw must not count against the next.
	for range 2 {
		var names []string
		err := s.List(context.Background(), "", func(o Object) error {
			names = append(names, o.Name)
			return nil
		})
		if err != nil || strings.Join(names, ",") != "b,a" {
			t.Fatalf("listed %v, %v", names, err)
		}
	}
}

func TestS3_WeakETag(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
		answerObject(w)
		w.Header().Set("ETag", `W/"abc"`)
	})
	s := openAt(t, srv.URL, "")
	for name, op := range map[string]func(Store) error{"put": put, "get": get} {
		if err := op(s); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "weak ETag") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The store's own timeout is not the caller's: the outcome is unknown.
func TestS3_Timeout(t *testing.T) {
	silent := func(http.ResponseWriter) {}
	stalledBody := func(w http.ResponseWriter) {
		answerObject(w)
		w.Header().Set("Content-Length", "5")
		w.(http.Flusher).Flush()
	}
	for name, c := range map[string]struct {
		op    func(Store) error
		first func(http.ResponseWriter)
	}{
		"put":      {put, silent},
		"get":      {get, silent},
		"get body": {get, stalledBody},
		"list":     {list, silent},
		"delete":   {del, silent},
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			srv := fakeServer(t, func(w http.ResponseWriter, _ *http.Request) {
				c.first(w)
				select {
				case <-release:
				case <-time.After(10 * time.Second):
				}
			})
			t.Cleanup(func() { close(release) }) // runs before srv.Close
			s := openAt(t, srv.URL, "")
			s.(*s3Store).timeout = 200 * time.Millisecond
			start := time.Now()
			err := c.op(s)
			if !errors.Is(err, ErrUnavailable) ||
				errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want ErrUnavailable", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("returned after %v", d)
			}
		})
	}
}

// ProxyFromEnvironment reads the environment once per process and never takes a
// proxy for localhost, so no request can show this.
func TestNewTransport_ProxyForHTTPSOnly(t *testing.T) {
	for secure, want := range map[bool]bool{false: false, true: true} {
		transport, err := newTransport(secure)
		if err != nil {
			t.Fatal(err)
		}
		if got := transport.Proxy != nil; got != want {
			t.Errorf("secure %v: proxy %v, want %v", secure, got, want)
		}
		if secure && transport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Errorf("minimum TLS version %x", transport.TLSClientConfig.MinVersion)
		}
	}
}

// tlsStorage is a small S3 over TLS that holds its objects in a Memory.
type tlsStorage struct {
	m *Memory
	// opened counts the connections.
	opened atomic.Int32
	// unsafe, when set, names the writes whose condition is checked in one
	// moment and applied in a later one. They wait for each other in between,
	// for at most window.
	unsafe func(name string) bool
	window time.Duration

	mu     sync.Mutex
	groups map[string]*writerGroup
}

type writerGroup struct {
	n    int
	full chan struct{}
}

func (f *tlsStorage) wait(key string) {
	f.mu.Lock()
	g := f.groups[key]
	if g == nil {
		g = &writerGroup{full: make(chan struct{})}
		f.groups[key] = g
	}
	if g.n++; g.n == probeWriters {
		close(g.full)
	}
	f.mu.Unlock()
	select {
	case <-g.full:
	case <-time.After(f.window):
	}
}

func (f *tlsStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := strings.TrimPrefix(r.URL.Path, "/"+testBucket+"/")
	body, err := io.ReadAll(r.Body)
	switch {
	case err != nil:
	case r.Method == http.MethodPut:
		c := Cond{IfMatch: strings.Trim(r.Header.Get("If-Match"), `"`), IfNoneMatch: r.Header.Get("If-None-Match") == "*"}
		if (c.IfMatch != "" || c.IfNoneMatch) && f.unsafe != nil && f.unsafe(name) {
			_, o, gerr := f.m.Get(ctx, name, 1<<20)
			if c.IfNoneMatch && gerr != nil || c.IfMatch != "" && o.ETag == c.IfMatch {
				f.wait(name + " " + c.IfMatch)
				c = Cond{}
			}
		}
		var etag string
		if etag, _, err = f.m.Put(ctx, name, body, c); err == nil {
			w.Header().Set("ETag", `"`+etag+`"`)
		}
	case r.Method == http.MethodDelete:
		if err = f.m.Delete(ctx, name); err == nil {
			w.WriteHeader(http.StatusNoContent)
		}
	case r.URL.Query().Has("prefix"):
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated>")
		err = f.m.List(ctx, r.URL.Query().Get("prefix"), func(o Object) error {
			fmt.Fprintf(w, "<Contents><Key>%s</Key><ETag>%s</ETag><Size>%d</Size>"+
				"<LastModified>1970-01-01T00:00:00Z</LastModified></Contents>", o.Name, o.ETag, o.Size)
			return nil
		})
		fmt.Fprint(w, "</ListBucketResult>")
	default:
		var data []byte
		var o Object
		if data, o, err = f.m.Get(ctx, name, 1<<20); err == nil {
			w.Header().Set("ETag", `"`+o.ETag+`"`)
			w.Header().Set("Last-Modified", o.Modified.Format(http.TimeFormat))
			w.Header().Set("Content-Length", fmt.Sprint(len(data)))
			_, _ = w.Write(data)
		}
	}
	switch {
	case errors.Is(err, ErrPrecondition):
		answerError(w, http.StatusPreconditionFailed, "PreconditionFailed", "no")
	case errors.Is(err, ErrNotFound):
		answerError(w, http.StatusNotFound, "NoSuchKey", "no")
	case err != nil:
		answerError(w, http.StatusBadRequest, "TestFailure", "no")
	}
}

// openTLS serves f over TLS, where every new connection takes dialDelay, and
// returns an S3 store for it.
func openTLS(t *testing.T, f *tlsStorage, dialDelay time.Duration) Store {
	t.Helper()
	f.m, f.groups = &Memory{}, map[string]*writerGroup{}
	srv := httptest.NewUnstartedServer(f)
	srv.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		time.Sleep(dialDelay)
		return nil, nil
	}}
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			f.opened.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	s := openAt(t, srv.URL, "")
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	s.(*s3Store).conns.TLSClientConfig.RootCAs = roots
	return s
}

// The first race is the only unsafe one here, and it starts with one connection
// open. Writers that had to dial first would arrive dialDelay after the first
// writer, which by then has waited window and written: one winner, and a storage
// found suitable.
func TestS3_ProbeWritersStartOnOpenConnections(t *testing.T) {
	f := &tlsStorage{
		unsafe: func(name string) bool { return strings.HasSuffix(name, "/race-replace-0") },
		window: 500 * time.Millisecond,
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := Probe(ctx, openTLS(t, f, time.Second))
	var failed *ProbeError
	if !errors.As(err, &failed) || !errors.Is(err, ErrUnsuitable) ||
		failed.Step != "accept only one of 8 writes at the same time" {
		t.Fatalf("got %v, want the race to find the storage unsuitable", err)
	}
}

// A sound storage passes, and every writer, check and delete after the first
// eight connections finds one open.
func TestS3_ProbeKeepsItsConnections(t *testing.T) {
	f := &tlsStorage{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := Probe(ctx, openTLS(t, f, 0)); err != nil {
		t.Fatal(err)
	}
	if n := f.opened.Load(); n != probeWriters {
		t.Errorf("%d connections, want %d", n, probeWriters)
	}
}
