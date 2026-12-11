package lakehouse

import (
	"net/http"
	"net/url"
)

func NewObjectStorageClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func ParsePresignedURL(rawURL string) (*url.URL, bool) {
	target, err := url.Parse(rawURL)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return nil, false
	}
	return target, true
}
