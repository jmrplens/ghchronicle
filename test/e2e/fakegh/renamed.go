package fakegh

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"
)

// RepoID is hello-world's id, which the listing and GET /repos/{r} answer
// with and which a rename keeps.
const RepoID = 1296269

// repoName is hello-world's name, the part of every fixture a rename changes.
const repoName = "hello-world"

// Rename makes the fake serve hello-world as octocat/<name> from now on, the
// way GitHub serves a repository renamed: every path and every answer under
// the new name, the old name answered 301 to /repositories/<id> on the API's
// own host (measured on 2026-12-08 for jmrplens/cxxward, renamed
// jmrplens/safekeel), and /repositories/<id> served as the repository. Each
// fixture's validator changes with the name, as an answer that now spells
// another name is another answer, so a client that kept the listing's ETag is
// served the new name rather than a 304 that would replay the old one.
func (s *Server) Rename(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renamed = name
}

// renamedTo is the name hello-world is served under, empty while it has its
// own.
func (s *Server) renamedTo() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renamed
}

// underItsName reads a request under the new name, or by id, as the same
// request for hello-world, which is what every route below is keyed by, and
// reports a request that names the old one, which is answered with the
// redirect instead.
func (s *Server) underItsName(r *http.Request) (*http.Request, bool) {
	renamed := s.renamedTo()
	if renamed == "" {
		return r, false
	}
	if under(r.URL.Path, repoPath) {
		return r, true
	}
	for _, alias := range []string{"/repos/" + Login + "/" + renamed, byIDPath} {
		if suffix, ok := cutRepo(r.URL.Path, alias); ok {
			routed := r.Clone(r.Context())
			routed.URL.Path = repoPath + suffix
			return routed, false
		}
	}
	return r, false
}

// byIDPath is where GitHub redirects a repository's old name to.
var byIDPath = "/repositories/" + strconv.Itoa(RepoID)

// movedPermanently is GitHub's answer to the old name: no body worth
// reading, and where the repository is now. Charged, as any request on the
// API is; whether GitHub charges a redirect is not measured.
func (s *Server) movedPermanently(r *http.Request) answer {
	suffix, _ := cutRepo(r.URL.Path, repoPath)
	location := s.srv.URL + byIDPath + suffix
	if r.URL.RawQuery != "" {
		location += "?" + r.URL.RawQuery
	}
	return answer{
		status: http.StatusMovedPermanently, contentType: jsonType, cost: 1, location: location,
		body: []byte(`{"message":"Moved Permanently","url":"` + location + `"}`),
	}
}

// renamedAnswer is an answer as it reads once hello-world has another name.
func (s *Server) renamedAnswer(a answer) answer {
	renamed := s.renamedTo()
	if renamed == "" || a.status == http.StatusMovedPermanently {
		return a
	}
	a.body = bytes.ReplaceAll(a.body, []byte(repoName), []byte(renamed))
	if a.etag != "" {
		a.etag = etagOf([]byte(a.etag + renamed))
	}
	return a
}

// under reports whether path is the repository at prefix or something in it.
func under(path, prefix string) bool {
	_, ok := cutRepo(path, prefix)
	return ok
}

// cutRepo is what follows the repository at prefix in path, and whether path
// is that repository or under it at all: /repos/octocat/hello-world-2 is not
// under /repos/octocat/hello-world.
func cutRepo(path, prefix string) (string, bool) {
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
		return "", false
	}
	return rest, true
}
