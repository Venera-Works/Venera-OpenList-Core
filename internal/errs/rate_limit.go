package errs

import (
	"net/http"
	"regexp"
)

// RateLimitError 保留服务端的重试时间，供嵌入宿主暂停整个账号。
type RateLimitError struct {
	RetryAfter string
}

func (e *RateLimitError) Error() string { return "HTTP 429: Too Many Requests" }

func RateLimited(header http.Header) *RateLimitError {
	return &RateLimitError{RetryAfter: SafeRetryAfter(header.Get("Retry-After"))}
}

// Business codes are distinct from HTTP status codes (especially 406).
// Never run the numeric checks against filenames, query strings or bodies.
func ResourceLimit(code int, messages ...string) bool {
	switch code {
	case 429, 5113, 406:
		return true
	}
	for _, message := range messages {
		if limitPhrase.MatchString(message) {
			return true
		}
	}
	return false
}

var limitPhrase = regexp.MustCompile(`(?i)too many requests|rate[ _-]?limit|throttl|quota[ _-]?exceeded|exceed[ _-]?max[ _-]?concurrency|请求(过于)?频繁|访问(过于)?频繁|操作(过于)?频繁|限流|频控`)

// ResourceStatus is for file operations only, never for token endpoints.
func ResourceStatus(status int, header http.Header) error {
	switch status {
	case http.StatusNotFound:
		return ObjectNotFound
	case http.StatusTooManyRequests:
		return RateLimited(header)
	}
	return nil
}
