package assistant

import (
	"fmt"
	"io"
	"net/http"
)

// maxResponseBytes is far more than maxOutputTokens need.
const maxResponseBytes = 4 << 20

// limitResponse is a middleware for both SDKs that refuses very large responses.
// The SDKs read all of a response into memory, and the server that sends it does
// not have to be a trusted one.
func limitResponse(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	res, err := next(req)
	if err == nil && res.Body != nil {
		res.Body = &limitedBody{ReadCloser: res.Body, left: maxResponseBytes}
	}
	return res, err
}

type limitedBody struct {
	io.ReadCloser
	left int
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p[:min(len(p), b.left+1)])
	if b.left -= n; b.left < 0 {
		return 0, fmt.Errorf("the response is larger than %d MB", maxResponseBytes>>20)
	}
	return n, err
}
