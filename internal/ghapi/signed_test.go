package ghapi

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// signed is the query of a storage address in these tests. Whoever holds the
// whole address can read the document for as long as it lives, and an error's
// text reaches the log and every store.
const signed = "sig=SECRET"

// closedPort is the address of a local port nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

// storageOf is the address of a server standing for object storage.
func storageOf(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// sentTo answers every request with a redirect to one address, which need not
// be one that parses.
func sentTo(address string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", address)
		w.WriteHeader(http.StatusFound)
	}
}

// unparsable has the signature in an address net/http cannot parse, and
// net/http quotes the whole of one of those in its own message.
const unparsable = "http://storage.example:port/b?" + signed

// signedRead is one caller of a path that ends in storage.
type signedRead struct {
	name string
	read func(c *Client) error
}

func signedReads() []signedRead {
	return []signedRead{
		{"GetReport", func(c *Client) error { return c.GetReport(context.Background(), fetchPath, &reportBody{}) }},
		{"GetText", func(c *Client) error { _, err := c.GetText(context.Background(), fetchPath); return err }},
		// net/http follows these two's redirects itself.
		{"GetJSON", func(c *Client) error {
			_, _, err := c.GetJSON(context.Background(), fetchPath, &reportBody{}, "")
			return err
		}},
		{"GetFresh", func(c *Client) error { return c.GetFresh(context.Background(), fetchPath, &reportBody{}) }},
	}
}

// wantUnsigned fails if the error is missing, gives the signature away or no
// longer says which request it was.
func wantUnsigned(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error, want one")
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Errorf("the signature is in the error: %v", err)
	}
	if !strings.Contains(err.Error(), fetchPath) {
		t.Errorf("the error does not name the request: %v", err)
	}
}

// TestAFailedRequestDoesNotNameTheSignedAddress: net/http names the address it
// could not reach, and a redirect's is a credential.
func TestAFailedRequestDoesNotNameTheSignedAddress(t *testing.T) {
	t.Parallel()
	closed := closedPort(t)
	for _, tc := range []struct {
		name  string
		where func(t *testing.T) string
	}{
		{"a connection refused", func(*testing.T) string { return closed + "/b?" + signed }},
		{"a name that does not resolve", func(*testing.T) string { return "http://storage.example.test/b?" + signed }},
		{"a storage that does not answer in time", func(t *testing.T) string {
			t.Helper()
			return storageOf(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }) + "/b?" + signed
		}},
		{"an address that does not parse", func(*testing.T) string { return unparsable }},
		{"a scheme nothing speaks", func(*testing.T) string { return "gopher://storage.example/b?" + signed }},
		{"an address with no host", func(*testing.T) string { return "http:///b?" + signed }},
		{"a storage that redirects to a closed port", func(t *testing.T) string {
			t.Helper()
			return storageOf(t, sentTo(closed+"/c?"+signed)) + "/b?" + signed
		}},
		{"a storage that redirects to what does not parse", func(t *testing.T) string {
			t.Helper()
			return storageOf(t, sentTo(unparsable)) + "/b?" + signed
		}},
		{"a storage that redirects to itself", func(t *testing.T) string {
			t.Helper()
			return storageOf(t, sentTo("/b?"+signed)) + "/b?" + signed
		}},
	} {
		for _, rd := range signedReads() {
			t.Run(tc.name+"/"+rd.name, func(t *testing.T) {
				t.Parallel()
				c, _ := newTestClient(t, sentTo(tc.where(t)))
				c.SetRetryPause(0)
				c.http.Timeout = 300 * time.Millisecond
				inner := c.http.Transport
				// Looked up here so that no test asks a resolver.
				c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if r.URL.Hostname() == "storage.example.test" {
						return nil, lookupFailed(r.URL.Hostname())
					}
					return inner.RoundTrip(r)
				})
				wantUnsigned(t, rd.read(c))
			})
		}
	}
}

// TestAnAnswerThatIsNotHTTPIsNotQuoted: net/http quotes the line it could not
// read, which in a broken redirect is the one with the address. The failure is
// of the request that was asked for, so the address in front of it stays.
func TestAnAnswerThatIsNotHTTPIsNotQuoted(t *testing.T) {
	t.Parallel()
	const address = "http://storage.example/b?" + signed
	const found = "HTTP/1.1 302 Found\r\n"
	for name, answer := range map[string]string{
		"a control character in the address": found + "Location: " + address + "&x=\x01\r\n\r\n",
		"an address broken over two lines":   found + "Location: http://storage.example/b\r\n?" + signed + "\r\n\r\n",
		"a header with no name":              found + ": " + address + "\r\n\r\n",
		"a first header that is indented":    found + " Location: " + address + "\r\n\r\n",
		"no status line":                     "Location:" + address + "\r\n\r\n",
		"a status that is the address":       "Location: " + address + "\r\n\r\n",
		"a version that is the address":      address + " 302 Found\r\n\r\n",
	} {
		for _, rd := range signedReads() {
			t.Run(name+"/"+rd.name, func(t *testing.T) {
				t.Parallel()
				raw := func(w http.ResponseWriter, _ *http.Request) {
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_, _ = conn.Write([]byte(answer))
					_ = conn.Close()
				}
				c, _ := newTestClient(t, raw)
				err := rd.read(c)
				wantUnsigned(t, err)
				if err != nil && !strings.Contains(err.Error(), errBadAnswer.Error()) {
					t.Errorf("err = %v, want it to say that the answer does not parse", err)
				}
				// The same from storage, where a redirect of its own is as secret.
				c, _ = newTestClient(t, sentTo(storageOf(t, raw)+"/b?"+signed))
				wantUnsigned(t, rd.read(c))
			})
		}
	}
}

// TestAFailedRequestKeepsItsCause: the family health rows group a failure by
// its cause, which has to survive the address being taken out.
func TestAFailedRequestKeepsItsCause(t *testing.T) {
	t.Parallel()
	slow := storageOf(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	for name, read := range map[string]func(*Client) error{
		"GetReport": signedReads()[0].read, "GetText": signedReads()[1].read,
	} {
		c, _ := newTestClient(t, sentTo(slow+"/b?"+signed))
		c.http.Timeout = 100 * time.Millisecond
		if err := read(c); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s timed out: %v, want the deadline in it", name, err)
		}
		refused, _ := newTestClient(t, sentTo(closedPort(t)+"/b?"+signed))
		if op, ok := errors.AsType[*net.OpError](read(refused)); !ok || op.Op != "dial" {
			t.Errorf("%s refused: no dial error left in it", name)
		}
	}
}

// TestAFailureOfTheAPIStillNamesItsAddress: the address asked for is not a
// secret, and it is how a wrong base URL shows.
func TestAFailureOfTheAPIStillNamesItsAddress(t *testing.T) {
	t.Parallel()
	c := New("test-token", time.Second)
	c.SetBaseURL(closedPort(t))
	for _, rd := range signedReads() {
		if err := rd.read(c); err == nil || !strings.Contains(err.Error(), c.base+fetchPath) {
			t.Errorf("%s: %v, want %s in it", rd.name, err, c.base+fetchPath)
		}
	}
}

// TestAStorageAnswerDoesNotQuoteTheSignature: storage explains a refusal by
// quoting the request, S3 in SignatureProvided and Azure in
// QueryParameterValue, so its body stays out of the error.
func TestAStorageAnswerDoesNotQuoteTheSignature(t *testing.T) {
	t.Parallel()
	for _, status := range []int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusGone, http.StatusTooManyRequests, http.StatusNotImplemented, http.StatusServiceUnavailable,
	} {
		for _, rd := range signedReads()[:2] {
			t.Run(http.StatusText(status)+"/"+rd.name, func(t *testing.T) {
				t.Parallel()
				blob := storageOf(t, func(w http.ResponseWriter, r *http.Request) {
					http.Error(w, "<SignatureProvided>"+r.URL.Query().Get("sig")+"</SignatureProvided>", status)
				})
				c, _ := newTestClient(t, sentTo(blob+"/b?"+signed))
				c.SetRetryPause(0)
				wantUnsigned(t, rd.read(c))
			})
		}
	}
}

// TestAStorageBodyThatFailsDoesNotNameTheAddress: what is left of an answer
// that began well.
func TestAStorageBodyThatFailsDoesNotNameTheAddress(t *testing.T) {
	t.Parallel()
	for name, h := range map[string]http.HandlerFunc{
		"cut short": truncated,
		"not JSON": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>" + signed))
		},
	} {
		c, _ := newTestClient(t, sentTo(storageOf(t, h)+"/b?"+signed))
		err := c.GetReport(context.Background(), fetchPath, &reportBody{})
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v, want an error without the signature", name, err)
		}
	}
}

// TestARetryOfStorageDoesNotNameTheAddress: the second of two attempts fails
// on its own path through sendTwice.
func TestARetryOfStorageDoesNotNameTheAddress(t *testing.T) {
	t.Parallel()
	for _, rd := range signedReads()[:2] {
		var asked atomic.Int32
		blob := storageOf(t, func(w http.ResponseWriter, _ *http.Request) {
			if asked.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			panic(http.ErrAbortHandler)
		})
		c, _ := newTestClient(t, sentTo(blob+"/b?"+signed))
		c.SetRetryPause(0)
		wantUnsigned(t, rd.read(c))
		if asked.Load() < 2 {
			t.Errorf("%s: storage was asked %d times, want a retry", rd.name, asked.Load())
		}
	}
}

// TestRedirectTargetDoesNotQuoteTheAddress holds the message by itself, since
// net/http refuses such an address before the client reads it.
func TestRedirectTargetDoesNotQuoteTheAddress(t *testing.T) {
	t.Parallel()
	_, err := redirectTarget(&http.Response{
		StatusCode: http.StatusFound,
		Header:     http.Header{"Location": {unparsable}},
		Request:    &http.Request{URL: &url.URL{Scheme: "https", Host: "api.github.com"}},
	})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v, want one without the signature", err)
	}
}

// TestAnAnswerWithoutTheTokenSaysNothingOfItsBudget: a base URL that is a
// proxy may leave a Location naming the real API as it is. The hop there goes
// without the token, rightly, and is answered with the anonymous budget of
// sixty an hour, which kept as the token's own stops every read until it
// resets. The two servers differ by host name, which is what net/http drops
// the token on.
func TestAnAnswerWithoutTheTokenSaysNothingOfItsBudget(t *testing.T) {
	t.Parallel()
	for _, rd := range signedReads() {
		t.Run(rd.name, func(t *testing.T) {
			t.Parallel()
			api := strings.Replace(storageOf(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					t.Error("the token left the base URL")
				}
				rateHeaders(w, "core", 60, 0, time.Now().Add(time.Hour))
				_, _ = w.Write([]byte(`{"packages":[]}`))
			}), "127.0.0.1", "localhost", 1)
			var asked atomic.Int32
			proxy, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/user" {
					asked.Add(1)
					_, _ = w.Write([]byte(`{}`))
					return
				}
				rateHeaders(w, "core", 5000, 4000, time.Now().Add(time.Hour))
				sentTo(api+"/repositories/401025/report")(w, r)
			})
			proxy.SetReserve(500, false)
			if err := rd.read(proxy); err != nil {
				t.Fatal(err)
			}
			if st, _ := proxy.RateFor("core"); st.Limit == 60 {
				t.Errorf("the budget is %+v, want nothing of the anonymous one", st)
			}
			if err := proxy.GetFresh(context.Background(), "/user", nil); err != nil || asked.Load() != 1 {
				t.Errorf("the next read: %v after %d requests, want it sent", err, asked.Load())
			}
		})
	}
}
