package teardown

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jmrplens/ghchronicle/v2/internal/config"
)

// influxGate answers a request to the fake InfluxDB 3 itself when it returns
// true, before the fake sees it: a server that refuses one question, or a
// connection that loses one answer, at a chosen point of a rewrite.
type influxGate func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool

// gatedInflux3 is the fake InfluxDB 3 of move_influx_test.go behind a gate.
func gatedInflux3(t *testing.T, gate influxGate) (*influx3Store, *config.InfluxSink) {
	t.Helper()
	s := &influx3Store{t: t, tables: map[string][]fakeRow{}, types: map[string]map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gate != nil && gate(s, w, r) {
			return
		}
		s.serve(w, r)
	}))
	t.Cleanup(srv.Close)
	return s, &config.InfluxSink{URL: srv.URL, Token: "t", Org: "o", Bucket: "github"}
}

// askedAs is a request as a gate matches it: the method, the path and the SQL.
func askedAs(r *http.Request) string {
	return r.Method + " " + r.URL.Path + " " + r.URL.Query().Get("q")
}

// refuseInflux answers a request the way InfluxDB 3 answers a query it will
// not run, and notes it, so that what a test says was sent includes it.
func refuseInflux(s *influx3Store, w http.ResponseWriter, r *http.Request) {
	s.q.note(r)
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = io.WriteString(w, `{"error":"query error: the server refused this one"}`)
}

// refusingNth refuses the nth request, counted from one, that asks something
// holding match, and passes every other.
func refusingNth(match string, nth int) influxGate {
	var mu sync.Mutex
	n := 0
	return func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(askedAs(r), match) {
			return false
		}
		mu.Lock()
		n++
		hit := n == nth
		mu.Unlock()
		if hit {
			refuseInflux(s, w, r)
		}
		return hit
	}
}

// refusingEvery refuses every request that asks something holding match.
func refusingEvery(match string) influxGate {
	return func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(askedAs(r), match) {
			return false
		}
		refuseInflux(s, w, r)
		return true
	}
}

// answeringWith answers every question holding match with body, as a server
// whose answer is not what the question asked for.
func answeringWith(match, body string) influxGate {
	return func(s *influx3Store, w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(askedAs(r), match) {
			return false
		}
		s.q.note(r)
		_, _ = io.WriteString(w, body)
		return true
	}
}

// influx2Ping is an InfluxDB 2 as /ping shows it, 2.7.12 measured, which
// notes every request it gets.
func influx2Ping(t *testing.T, q *requests) *config.InfluxSink {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q.note(r)
		if r.URL.Path == "/ping" {
			w.Header().Set("X-Influxdb-Version", "v2.7.12")
			w.Header().Set("X-Influxdb-Build", "OSS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	return &config.InfluxSink{URL: srv.URL, Token: "t", Org: "o", Bucket: "github"}
}
