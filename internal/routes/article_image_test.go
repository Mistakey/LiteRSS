package routes

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type imageTestTransport func(*http.Request) (*http.Response, error)

func (f imageTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestArticleImageRetriesForbiddenWithOnlyArticleOrigin(t *testing.T) {
	const target = "http://cdn.example.com/a.jpg?imageView2/2/w/1120&q=90"
	const redirected = "https://img.example.net/redirected.jpg"
	const jpeg = "\xff\xd8\xffimage"
	var calls int
	client := &http.Client{Transport: imageTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Fatal("client credentials were forwarded")
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "LiteRSS/") {
			t.Error("download did not identify LiteRSS")
		}
		status, body := http.StatusFound, ""
		h := make(http.Header)
		h.Set("Location", redirected)
		switch calls {
		case 1:
			if r.URL.String() != target {
				t.Fatalf("request %d URL = %s", calls, r.URL)
			}
		case 2:
			status = http.StatusForbidden
		case 3:
			status, body = http.StatusOK, jpeg
			if r.URL.String() != redirected || r.Host != "img.example.net" {
				t.Fatalf("retry URL = %s, Host = %q", r.URL, r.Host)
			}
		default:
			t.Fatal("too many attempts")
		}
		want := ""
		if calls >= 3 {
			want = "https://example.org/"
		}
		if got := r.Header.Get("Referer"); got != want {
			t.Errorf("request %d Referer = %q, want %q", calls, got, want)
		}
		return &http.Response{StatusCode: status, Header: h, Request: r, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	req := httptest.NewRequest(http.MethodGet, "/api/images/article?url="+url.QueryEscape(target)+
		"&source="+url.QueryEscape("https://example.org/article?secret=1"), nil)
	req.Header.Set("Authorization", "Bearer local")
	req.Header.Set("Cookie", "local=value")
	rec := httptest.NewRecorder()
	ArticleImage(client).ServeHTTP(rec, req)
	if calls != 3 || rec.Code != http.StatusOK || rec.Body.String() != jpeg ||
		rec.Header().Get("Content-Type") != "image/jpeg" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected image after %d calls: %d %v %q", calls, rec.Code, rec.Header(), rec.Body)
	}
}

func TestArticleImageRejectsNonRasterAndOverLimit(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		length     int64
	}{
		{name: "html", status: 200, body: "<html><script>alert(1)</script>"},
		{name: "svg", status: 200, body: "<svg xmlns='http://www.w3.org/2000/svg'></svg>"},
		{name: "oversized", status: 200, length: maxArticleImageBytes + 1},
		{name: "not found", status: 404},
		{name: "private origin", status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			client := &http.Client{Transport: imageTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"image/jpeg"}},
					Body: io.NopCloser(strings.NewReader(tc.body)), ContentLength: tc.length}, nil
			})}
			rec := httptest.NewRecorder()
			ArticleImage(client).ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
				"/api/images/article?url=https://example.org/a.jpg&source=http://nas.local/path", nil))
			if rec.Code != http.StatusBadGateway || calls != 1 {
				t.Fatalf("unexpected status %d after %d calls", rec.Code, calls)
			}
		})
	}
}
