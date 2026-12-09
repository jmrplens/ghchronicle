package ghapi

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// cutAnswer answers a query the way GitHub ended ten of them in the
// production proxy's log from 2026-09-11 to 2026-12-09: a 200 after the
// gateway's ten seconds, uncharged, with a body that is empty or breaks off.
//
// wait is how long the answer takes; early sends the headers at once and
// breaks the body off after wait, and otherwise nothing is sent until then.
// body is what is written before it breaks off, under a Content-Length longer
// than it, which the server cannot keep, so it closes the connection and the
// client's read fails cut short. An empty body declares no length and is
// whole, as GitHub's empty answers were.
type cutAnswer struct {
	contentType string
	body        string
	wait        time.Duration
	early       bool
}

func (a cutAnswer) serve(w http.ResponseWriter) {
	if !a.early {
		time.Sleep(a.wait)
	}
	w.Header().Set("Content-Type", a.contentType)
	if a.body != "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(a.body)+4096))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(a.body))
	if a.early {
		w.(http.Flusher).Flush()
		time.Sleep(a.wait)
	}
}

// cutQueries is a client whose server answers every query with a, and the
// count of queries it was asked.
func cutQueries(t *testing.T, a cutAnswer) (*Client, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		asked.Add(1)
		a.serve(w)
	})
	return c, &asked
}

// everyQueryEntry is every way a query is sent; all three go through one
// function today, and this holds them to it.
var everyQueryEntry = map[string]func(*Client) error{
	"GraphQL": func(c *Client) error {
		var out struct{ Viewer struct{ Login string } }
		return c.GraphQL(context.Background(), "query { viewer { login } }", aPage, &out)
	},
	"GraphQLPartial": func(c *Client) error {
		var out struct{ Viewer struct{ Login string } }
		return c.GraphQLPartial(context.Background(), "query { viewer { login } }", aPage, &out)
	},
	"GraphQLRate": func(c *Client) error {
		_, err := c.GraphQLRate(context.Background())
		return err
	},
}

// cutPage is the start of a commit page, which is where the 438,528 bytes
// GitHub sent of jmrplens/kleidos on 2026-12-09 broke off: in the middle of
// the data.
const cutPage = `{"data":{"ghcRateLimit":{"limit":5000,"cost":1},"repository":{"defaultBranchRef":{"target":{"history":{"nodes":[{"oid":"5044a832`

// TestAnAnswerCutShortAtTheWindowIsGitHubsTimeout is the ten answers of the
// production proxy's log: status 200 after 11.13 to 11.19 seconds, empty or
// broken off, which the service logged as "graphql: EOF" and "graphql:
// unexpected EOF", failures, where a smaller page would have been answered.
// It is the timeout a 502 or a 504 after the window is, through every entry
// point, and like that one it is not asked again: the same query would only
// run out again. The window is shortened so the fake takes it for real.
func TestAnAnswerCutShortAtTheWindowIsGitHubsTimeout(t *testing.T) {
	t.Parallel()
	cases := map[string]cutAnswer{
		"broken off, headers at once": {contentType: "application/json; charset=utf-8", body: cutPage, wait: 60 * time.Millisecond, early: true},
		"broken off, headers late":    {contentType: "application/json; charset=utf-8", body: cutPage, wait: 60 * time.Millisecond},
		"empty":                       {contentType: "application/json; charset=utf-8", wait: 60 * time.Millisecond},
		"not JSON and broken off":     {contentType: "text/html", body: "<html><body>", wait: 60 * time.Millisecond, early: true},
	}
	for name, answer := range cases {
		for entry, query := range everyQueryEntry {
			t.Run(name+"/"+entry, func(t *testing.T) {
				t.Parallel()
				c, asked := cutQueries(t, answer)
				c.SetTimeoutWindow(30 * time.Millisecond)
				err := query(c)
				if tl, ok := errors.AsType[*TooLargeError](err); !ok || tl.Status != http.StatusOK || !tl.Cut {
					t.Errorf("err = %v, want GitHub's timeout, a 200 cut short", err)
				}
				if n := asked.Load(); n != 1 {
					t.Errorf("the server saw %d queries, want one: the timeout is not asked again", n)
				}
			})
		}
	}
}

// TestAnAnswerCutShortUnderTheWindowIsNotTheTimeout: nothing in the proxy's
// log ran out before the window, so an answer that does is not GitHub's
// timeout, and halving a page for it would shrink a walk for nothing. It is
// the failure it was before, asked once. A whole answer that is not JSON is
// no cut whenever it comes, and stays a StatusError; so does an empty 500
// past the window, whose status already says what happened.
func TestAnAnswerCutShortUnderTheWindowIsNotTheTimeout(t *testing.T) {
	t.Parallel()
	quick := []struct {
		name   string
		answer cutAnswer
		want   error
	}{
		{"empty", cutAnswer{contentType: "application/json"}, io.EOF},
		{"broken off", cutAnswer{contentType: "application/json", body: cutPage, early: true}, io.ErrUnexpectedEOF},
	}
	for _, tc := range quick {
		t.Run("a quick answer "+tc.name, func(t *testing.T) {
			t.Parallel()
			c, asked := cutQueries(t, tc.answer)
			err := everyQueryEntry["GraphQL"](c)
			if _, tooLarge := errors.AsType[*TooLargeError](err); tooLarge || !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v and not the timeout", err, tc.want)
			}
			if n := asked.Load(); n != 1 {
				t.Errorf("the server saw %d queries, want one", n)
			}
		})
	}
	t.Run("a whole HTML 200 past the window", func(t *testing.T) {
		t.Parallel()
		page := "<html><body>Unicorn</body></html>"
		c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(60 * time.Millisecond)
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(page))
		})
		c.SetTimeoutWindow(30 * time.Millisecond)
		err := everyQueryEntry["GraphQL"](c)
		if se, ok := errors.AsType[*StatusError](err); !ok || se.Code != http.StatusOK || se.Body != page {
			t.Errorf("err = %v, want the page as a StatusError", err)
		}
	})
	t.Run("an empty 500 past the window", func(t *testing.T) {
		t.Parallel()
		var asked atomic.Int32
		c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			asked.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		})
		c.SetTimeoutWindow(0)
		err := everyQueryEntry["GraphQL"](c)
		if se, ok := errors.AsType[*StatusError](err); !ok || se.Code != http.StatusInternalServerError {
			t.Errorf("err = %v, want the 500 as a StatusError", err)
		}
		if n := asked.Load(); n != 2 {
			t.Errorf("the server saw %d queries, want the 500 and its one retry", n)
		}
	})
}
