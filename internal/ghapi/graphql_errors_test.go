package ghapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// answering is a client whose every query is answered with body.
func answering(t *testing.T, body string) *Client {
	t.Helper()
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	return c
}

// undefinedStatus is what a schema without issue statuses answers a query
// that asks for one: the shape measured on 2026-12-14 against a field Issue
// does not have, HTTP 200, no data, no type, and the refusal in extensions.
const undefinedStatus = `{"errors":[{"path":["query","repository","issues","nodes","status"],` +
	`"extensions":{"code":"undefinedField","typeName":"Issue","fieldName":"status"},` +
	`"locations":[{"line":1,"column":96}],"message":"Field 'status' doesn't exist on type 'Issue'"}]}`

// TestAFieldTheSchemaLacksIsTyped: the refusal comes back as a QueryError
// that says which field of which type, through any wrapping, and its text is
// the one the same answer gave before the errors were kept.
func TestAFieldTheSchemaLacksIsTyped(t *testing.T) {
	t.Parallel()
	err := answering(t, undefinedStatus).GraphQL(context.Background(), "{}", nil, &map[string]any{})
	if _, ok := errors.AsType[*QueryError](err); !ok {
		t.Fatalf("err = %#v, want a *QueryError", err)
	}
	if got, want := err.Error(), "graphql: : Field 'status' doesn't exist on type 'Issue'"; got != want {
		t.Errorf("text = %q, want it unchanged, %q", got, want)
	}
	if !UndefinedField(err, "Issue", "status") {
		t.Error("UndefinedField(Issue, status) = false on the measured answer")
	}
	if !UndefinedField(fmt.Errorf("issues of o/n: %w", err), "Issue", "status") {
		t.Error("a wrapped refusal is not read")
	}
	for _, other := range [][2]string{{"Issue", "title"}, {"PullRequest", "status"}} {
		if UndefinedField(err, other[0], other[1]) {
			t.Errorf("UndefinedField(%s, %s) = true for another field", other[0], other[1])
		}
	}
	if UndefinedField(nil, "Issue", "status") || UndefinedField(errors.New(err.Error()), "Issue", "status") {
		t.Error("only the errors GitHub sent are read, never a text")
	}
	if ResourceLimited(err) {
		t.Error("a field the schema lacks is not the resource limit")
	}
}

// resourceLimited is the shape of GitHub's resource limit as measured on
// 2026-12-14: HTTP 200, data with the fields past the limit null, and an
// error per such field whose path starts at its alias.
const resourceLimited = `{"data":{"r0":{"deployments":{"nodes":[{"state":null,"creator":null}]}},"r1":null},` +
	`"errors":[{"type":"RESOURCE_LIMITS_EXCEEDED","path":["r0","deployments","nodes",0,"state"],` +
	`"locations":[{"line":3,"column":3}],"message":"Resource limits for this query exceeded."},` +
	`{"type":"RESOURCE_LIMITS_EXCEEDED","path":["r1","deployments"],` +
	`"locations":[{"line":4,"column":3}],"message":"Resource limits for this query exceeded."}]}`

// TestResourceLimitedReadsEveryWayTheLimitArrives: the limit is read off the
// errors' type whether the answer came through GraphQL or GraphQLPartial,
// with data beside it or none, and only off what GitHub sent.
func TestResourceLimitedReadsEveryWayTheLimitArrives(t *testing.T) {
	t.Parallel()
	dataless := `{"errors":[{"type":"RESOURCE_LIMITS_EXCEEDED","path":["r0"],"message":"Resource limits for this query exceeded."}]}`
	cases := []struct {
		name    string
		body    string
		partial bool
	}{
		{"with data, through GraphQL", resourceLimited, false},
		{"with data, through GraphQLPartial", resourceLimited, true},
		{"without data, through GraphQL", dataless, false},
		{"without data, through GraphQLPartial", dataless, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := answering(t, tc.body)
			var out map[string]any
			ask := c.GraphQL
			if tc.partial {
				ask = c.GraphQLPartial
			}
			err := ask(context.Background(), "{}", nil, &out)
			if !ResourceLimited(err) {
				t.Fatalf("ResourceLimited(%#v) = false", err)
			}
			if got, want := err.Error(), "graphql: RESOURCE_LIMITS_EXCEEDED: Resource limits for this query exceeded."; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
			_, isQuery := errors.AsType[*QueryError](err)
			_, isPartial := errors.AsType[*PartialError](err)
			if isQuery == tc.partial || isPartial != tc.partial {
				t.Errorf("err = %T, want a PartialError only from GraphQLPartial", err)
			}
		})
	}

	notFound := answering(t, `{"data":{"r0":null},"errors":[{"type":"NOT_FOUND","path":["r0"],"message":"Could not resolve to a Repository"}]}`)
	err := notFound.GraphQL(context.Background(), "{}", nil, &map[string]any{})
	if ResourceLimited(err) {
		t.Error("a NOT_FOUND alone is not the resource limit")
	}
	if ResourceLimited(nil) || ResourceLimited(&TooLargeError{Status: http.StatusBadGateway}) {
		t.Error("nothing but the errors' type is the resource limit")
	}
	if ResourceLimited(errors.New("graphql: RESOURCE_LIMITS_EXCEEDED: Resource limits for this query exceeded.")) {
		t.Error("the limit is matched on the type GitHub sent, never on a text")
	}
	mixed := answering(t, `{"data":{"r0":null,"r1":null},"errors":[`+
		`{"type":"NOT_FOUND","path":["r0"],"message":"Could not resolve to a Repository"},`+
		`{"type":"RESOURCE_LIMITS_EXCEEDED","path":["r1","deployments"],"message":"Resource limits for this query exceeded."}]}`)
	if err := mixed.GraphQL(context.Background(), "{}", nil, &map[string]any{}); !ResourceLimited(err) {
		t.Error("a limit behind another alias's NOT_FOUND is still the limit")
	}
}
