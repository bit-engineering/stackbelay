package web

import (
	"context"

	"github.com/bit-engineering/stackbelay/internal/auth"
	"github.com/bit-engineering/stackbelay/internal/store"
)

// stackPermissions is a user's stack permissions for one request: the
// single lookup every "may the user do X on stack Y" check shares, so
// the visibility rule exists once (authorization code that drifts is
// risky). Admins carry no map: auth.Allowed grants them everything, and
// a missing entry reads as the zero Permission (no grant) for display.
type stackPermissions struct {
	user  store.User
	perms map[int64]store.Permission
}

// permissionsOf loads the user's stack permissions.
func (s *Server) permissionsOf(ctx context.Context, user store.User) (stackPermissions, error) {
	if user.IsAdmin {
		return stackPermissions{user: user}, nil
	}
	perms, err := s.Store.PermissionsForUser(ctx, user.ID)
	if err != nil {
		return stackPermissions{}, err
	}
	return stackPermissions{user: user, perms: perms}, nil
}

// may reports whether the user may do action on the stack.
func (p stackPermissions) may(stackID int64, action auth.Action) bool {
	return auth.Allowed(p.user, p.perms[stackID], action)
}

// permission returns the user's grant on the stack: the zero Permission
// when there is none (also for admins, who see no grant in the UI).
func (p stackPermissions) permission(stackID int64) store.Permission {
	return p.perms[stackID]
}
