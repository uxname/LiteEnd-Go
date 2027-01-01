package graph

import (
	"context"
	"net/http"
	"strings"

	"github.com/99designs/gqlgen/graphql"

	"github.com/uxname/liteend-go/internal/auth"
	"github.com/uxname/liteend-go/internal/graph/resolver"
	"github.com/uxname/liteend-go/internal/logger"
)

type accessLevel int

// The zero value is "not declared", which is refused.
const (
	levelPublic accessLevel = iota + 1
	levelSignedIn
	levelPermission
)

// access says who may call one root field.
type access struct {
	level      accessLevel
	permission auth.Permission
}

var (
	public   = access{level: levelPublic}   //nolint:gochecknoglobals // constant-like value
	signedIn = access{level: levelSignedIn} //nolint:gochecknoglobals // constant-like value
)

func needs(p auth.Permission) access { return access{level: levelPermission, permission: p} }

// fieldAccess declares who may call every Query, Mutation and Subscription field:
// the one place, checked for all of them by enforceAccess (ADR-0008). A field
// missing here is refused, and TestEveryRootFieldDeclaresItsAccess fails.
var fieldAccess = map[string]access{ //nolint:gochecknoglobals // static table
	"Query.me":              signedIn,
	"Query.testTranslation": needs(auth.PermissionDevTools),
	"Query.echo":            needs(auth.PermissionDevTools),
	"Query.debug":           needs(auth.PermissionDevTools),
	"Query.profiles":        needs(auth.PermissionProfilesView),
	"Query.profilePage":     needs(auth.PermissionProfilesView),

	"Mutation.updateProfile": signedIn,
	"Mutation.removeAvatar":  signedIn,
	"Mutation.addTestJob":    signedIn,
	"Mutation.echo":          needs(auth.PermissionDevTools),

	"Mutation.setProfileRoles": needs(auth.PermissionProfilesManage),
	"Mutation.blockProfile":    needs(auth.PermissionProfilesManage),
	"Mutation.unblockProfile":  needs(auth.PermissionProfilesManage),

	"Subscription.profileUpdated": signedIn,
}

// enforceAccess applies rules to every root field before its resolver runs.
func enforceAccess(rules map[string]access) graphql.FieldMiddleware {
	return func(ctx context.Context, next graphql.Resolver) (any, error) {
		fc := graphql.GetFieldContext(ctx)
		switch fc.Object {
		case "Query", "Mutation", "Subscription":
		default:
			return next(ctx)
		}
		// Introspection has its own switch: it is off in production. Refused here,
		// or gqlgen's own error would be answered and logged as our fault.
		if strings.HasPrefix(fc.Field.Name, "__") {
			if graphql.HasOperationContext(ctx) && graphql.GetOperationContext(ctx).DisableIntrospection {
				return nil, resolver.ClientError("introspection is disabled", "INTROSPECTION_DISABLED", http.StatusForbidden)
			}
			return next(ctx)
		}
		if err := authorize(ctx, rules, fc.Object+"."+fc.Field.Name); err != nil {
			return nil, err
		}
		return next(ctx)
	}
}

// authorize answers with the auth error the caller of this field gets, or nil.
func authorize(ctx context.Context, rules map[string]access, field string) error {
	rule := rules[field]
	var err error
	switch rule.level {
	case levelPublic:
	case levelSignedIn:
		_, err = auth.Require(ctx)
	case levelPermission:
		_, err = auth.RequirePermission(ctx, rule.permission)
	default:
		logger.From(ctx).Error("graphql_field_undeclared", "field", field)
		err = auth.ErrForbidden
	}
	return err
}
