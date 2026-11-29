package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

func TestSocketPostBodyOwnershipAtRetentionLimit(t *testing.T) {
	fresh(t)
	rs := responsesSocket{o: &socketOrigin{req: httptest.NewRequest(http.MethodGet, "/v1/responses", nil)}}
	for _, size := range []int{64, promptBodyMax, promptBodyMax + 1} {
		body := bytes.Repeat([]byte(" "), size+1)
		if size <= promptBodyMax {
			body = body[:size:size]
		} else {
			body = body[:size] // large turns can reuse excess-capacity buffers
		}
		copy(body, `{"input":[]}`)
		req, _ := rs.request(t.Context(), body, false)
		got, status, err := readBoundedRequestBody(httptest.NewRecorder(), req, requestLimits{body: int64(size)})
		if err != nil || status != 0 || !bytes.Equal(got, body) {
			t.Fatalf("%d-byte turn changed: status %d, %v", size, status, err)
		}
		if &got[0] != &body[0] {
			t.Errorf("%d-byte turn was copied for the synthetic POST", size)
		}
		var tr trace
		tr.keepPromptBody(settings.ReadRequestTextPolicy(), 1, provider.Responses, got, false, true)
		if size > promptBodyMax {
			if len(tr.bodies) != 0 {
				t.Fatalf("prompt card retained a %d-byte turn", size)
			}
		} else if len(tr.bodies) != 1 || !bytes.Equal(tr.bodies[0].body, got) || &tr.bodies[0].body[0] == &body[0] {
			t.Fatalf("prompt card did not keep independent bytes for a %d-byte turn", size)
		}
	}
}

func TestSocketPostBodyLimitDoesNotTrustDeclaredLength(t *testing.T) {
	body := bytes.Repeat([]byte(" "), promptBodyMax+1)
	copy(body, `{"input":[]}`)
	rs := responsesSocket{o: &socketOrigin{req: httptest.NewRequest(http.MethodGet, "/v1/responses", nil)}}
	req, _ := rs.request(t.Context(), body, false)
	req.ContentLength = 1
	if _, status, err := readBoundedRequestBody(httptest.NewRecorder(), req, requestLimits{body: 1024}); status != http.StatusRequestEntityTooLarge || err == nil {
		t.Fatalf("large socket body with a short declared length: status %d, %v", status, err)
	}
}
