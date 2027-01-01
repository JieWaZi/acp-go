package acpmeta

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// AccountUsageRateLimit applies to a read-only quota query, never model availability.
type AccountUsageRateLimit struct {
	// RetryAfter is the provider's bounded delay. Zero leaves pacing to the host.
	RetryAfter time.Duration
}

func (*AccountUsageRateLimit) Error() string {
	return "subscription usage query rate limited"
}

// NewAccountUsageRateLimit accepts a delay or HTTP date without retaining response headers.
func NewAccountUsageRateLimit(header string, now time.Time) *AccountUsageRateLimit {
	const ceiling = 24 * time.Hour
	header = strings.TrimSpace(header)
	var delay time.Duration
	if seconds, err := strconv.ParseFloat(header, 64); err == nil && seconds > 0 && !math.IsInf(seconds, 0) {
		delay = time.Duration(math.Ceil(min(seconds, ceiling.Seconds())*1000)) * time.Millisecond
	} else if at, err := http.ParseTime(header); err == nil && at.After(now) {
		delay = min(at.Sub(now), ceiling)
	}
	return &AccountUsageRateLimit{RetryAfter: delay}
}
