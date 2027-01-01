package graph

import (
	"context"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/db/sqlc"
	"github.com/uxname/liteend-go/internal/graph/generated"
	"github.com/uxname/liteend-go/internal/graph/resolver"
)

func rootFields() map[string]bool {
	schema := generated.NewExecutableSchema(generated.Config{}).Schema()
	fields := map[string]bool{}
	for _, def := range []*ast.Definition{schema.Query, schema.Mutation, schema.Subscription} {
		for _, f := range def.Fields {
			if !strings.HasPrefix(f.Name, "__") {
				fields[def.Name+"."+f.Name] = true
			}
		}
	}
	return fields
}

// A new root field without a line in fieldAccess fails here, and so does a line
// left behind by a removed field.
func TestEveryRootFieldDeclaresItsAccess(t *testing.T) {
	t.Parallel()
	fields := rootFields()
	require.NotEmpty(t, fields)
	for name := range fields {
		require.NotZero(t, fieldAccess[name].level, "%s: declare its access in internal/graph/access.go", name)
	}
	for name, rule := range fieldAccess {
		require.True(t, fields[name], "%s is declared but not in the schema", name)
		// A stream is checked when it starts, so a revoked permission would not end it.
		if strings.HasPrefix(name, "Subscription.") {
			require.NotEqual(t, levelPermission, rule.level,
				"%s: a permission on a subscription needs a re-check per event first", name)
		}
	}
}

// The permissions the schema offers a client and the ones the code grants match.
func TestPermissionEnumMatchesTheCode(t *testing.T) {
	t.Parallel()
	var inSchema []auth.Permission
	for _, v := range generated.NewExecutableSchema(generated.Config{}).Schema().Types["Permission"].EnumValues {
		inSchema = append(inSchema, auth.Permission(v.Name))
	}
	require.ElementsMatch(t, auth.PermissionsOf([]sqlc.ProfileRole{sqlc.ProfileRoleADMIN, sqlc.ProfileRoleUSER}), inSchema)
}

// gate runs the middleware for one field and reports whether the resolver ran.
func gate(ctx context.Context, rules map[string]access, object, field string) (bool, error) {
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{
		Object: object, Field: graphql.CollectedField{Field: &ast.Field{Name: field}},
	})
	ran := false
	_, err := enforceAccess(rules)(ctx, func(context.Context) (any, error) { ran = true; return ran, nil })
	return ran, err
}

func TestEnforceAccess(t *testing.T) {
	t.Parallel()
	anonymous := context.Background()
	user := auth.WithUser(anonymous, &sqlc.Profile{ID: 2, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleUSER}})
	admin := auth.WithUser(anonymous, &sqlc.Profile{ID: 1, Roles: []sqlc.ProfileRole{sqlc.ProfileRoleADMIN}})
	rules := map[string]access{
		"Query.open": public, "Query.mine": signedIn, "Query.theirs": needs(auth.PermissionProfilesView),
		"Query.zero": {},
	}
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		field string
		want  error
	}{
		{"public for anyone", anonymous, "open", nil},
		{"signed in refuses anonymous", anonymous, "mine", auth.ErrUnauthenticated},
		{"signed in", user, "mine", nil},
		{"permission refuses anonymous", anonymous, "theirs", auth.ErrUnauthenticated},
		{"permission refuses a user", user, "theirs", auth.ErrForbidden},
		{"permission", admin, "theirs", nil},
		{"undeclared is refused even to an admin", admin, "brandNew", auth.ErrForbidden},
		{"an empty declaration is refused", admin, "zero", auth.ErrForbidden},
		{"introspection", anonymous, "__schema", nil},
	} {
		ran, err := gate(tc.ctx, rules, "Query", tc.field)
		require.ErrorIs(t, err, tc.want, tc.name)
		require.Equal(t, tc.want == nil, ran, tc.name)
	}
	ran, err := gate(anonymous, rules, "Profile", "bio")
	require.NoError(t, err, "only root fields are gated")
	require.True(t, ran)
}

// A block applies to the next operation on an open socket, subscriptions included,
// without waiting for the timer that closes the socket.
func TestWebsocket_BlockedUserCannotSubscribe(t *testing.T) {
	t.Parallel()
	a := &blockableAuth{}
	url, _ := wsTestServer(t, newHandler(&resolver.Resolver{}, a, nil, true, nil, testLimits))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)
	a.block.Store(true)

	frames := wsRun(t, conn, "1", "subscription { profileUpdated { id } }")

	require.Contains(t, string(frames[0].Payload), `"ACCOUNT_BLOCKED"`)
}

// Through the real handler, over a socket: the admin utilities check nothing
// themselves, so only the gate stands between a plain user and them.
func TestWebsocket_AdminFieldsAreRefusedToAUser(t *testing.T) {
	t.Parallel()
	url, _ := wsTestServer(t, mockHandler(&resolver.Resolver{}))
	conn := wsDial(t, url, map[string]any{})
	wsAck(t, conn)

	for i, query := range []string{
		`{ echo(text: "x") }`, `mutation { echo(text: "x") }`, `{ debug }`, `{ testTranslation(username: "x") }`,
	} {
		frames := wsRun(t, conn, string(rune('a'+i)), query)
		require.Contains(t, string(frames[0].Payload), `"FORBIDDEN"`, query)
	}
}
