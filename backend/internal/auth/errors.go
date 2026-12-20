package auth

import "errors"

// Domain errors. The HTTP layer maps these to status codes; the service never
// returns a raw database error to a caller.
var (
	ErrWeakPassword       = errors.New("auth: password does not meet the policy")
	ErrEmailTaken         = errors.New("auth: email already registered")
	ErrInvalidCredentials = errors.New("auth: invalid email or password")
	ErrAccountDisabled    = errors.New("auth: account is disabled")
	ErrTokenExpired       = errors.New("auth: token expired")
	ErrTokenInvalid       = errors.New("auth: token invalid")
	ErrTokenReuse         = errors.New("auth: refresh token reuse detected")
	ErrTooManyAttempts    = errors.New("auth: too many attempts, try again later")
	ErrUnauthenticated    = errors.New("auth: authentication required")
	ErrForbidden          = errors.New("auth: insufficient role")
	// ErrBadResetToken covers unknown, expired and already-used reset links.
	// One error for all three: telling a caller which it was would let them
	// probe for tokens that exist.
	ErrBadResetToken = errors.New("auth: this reset link is invalid or has expired")
)

// MinPasswordLength is the floor enforced at the service layer (the DB never
// sees a plaintext password, so it cannot check this).
const MinPasswordLength = 10
