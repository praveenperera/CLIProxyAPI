package auth

import "errors"

// IsQuotaCooldownWithUnauthorized reports whether only quota and terminal
// authorization failures block a local pool with a known recovery time
func IsQuotaCooldownWithUnauthorized(err error) bool {
	var unavailable *authUnavailableError
	if !errors.As(err, &unavailable) || unavailable == nil || unavailable.retryAfter <= 0 {
		return false
	}
	reasons := unavailable.blockingReasons
	return reasons.QuotaCooldown > 0 && reasons.Unauthorized > 0 && reasons.TemporaryOverload == 0 && reasons.Other == 0
}
