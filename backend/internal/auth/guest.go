package auth

import "context"

// ProjectGuest is an anonymous principal with access to exactly one project.
// It is deliberately outside CurrentUser and UserID, which only represent
// signed-in accounts.
type ProjectGuest struct {
	UserID, ProjectID, Role string
	csrf                    string
}

type projectGuestKey struct{}

func WithProjectGuest(ctx context.Context, guest ProjectGuest, cookie string) context.Context {
	guest.csrf = csrfToken("project-guest:" + guest.ProjectID + ":" + cookie)
	return context.WithValue(ctx, projectGuestKey{}, guest)
}

func ProjectGuestFor(ctx context.Context, projectID string) (ProjectGuest, bool) {
	guest, ok := ctx.Value(projectGuestKey{}).(ProjectGuest)
	return guest, ok && guest.ProjectID == projectID
}

// ProjectUserID includes guests only at explicitly permitted project routes.
func ProjectUserID(ctx context.Context, projectID string) (string, bool) {
	if id, ok := UserID(ctx); ok {
		return id, true
	}
	guest, ok := ProjectGuestFor(ctx, projectID)
	return guest.UserID, ok
}

// SecureCookies reports whether the configured HTTPS site uses host-prefixed cookies.
func (s *Service) SecureCookies() bool { return s.secure }
