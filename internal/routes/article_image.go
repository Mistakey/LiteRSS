package routes

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"LiteRSS/internal/version"
)

const maxArticleImageBytes = 20 << 20

// ArticleImage loads public article images through the configured proxy. The
// supplied client must validate the actual connection target on every dial.
func ArticleImage(client *http.Client) http.Handler {
	upstream := *client
	upstream.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return http.ErrUseLastResponse
		}
		// net/http can set the previous image URL (including signed queries)
		// as the referrer. Keep only the intended article origin.
		setImageReferer(req, via[0].Header.Get("Referer"))
		return nil
	}
	active := make(chan struct{}, 6)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		query := r.URL.Query()
		target := imageWebURL(query.Get("url"))
		if target == nil {
			http.Error(w, "invalid article image URL", http.StatusBadRequest)
			return
		}
		source := imageWebURL(query.Get("source"))
		referer := ""
		if source != nil && publicArticleHost(source.Hostname()) {
			referer = (&url.URL{Scheme: source.Scheme, Host: source.Host, Path: "/"}).String()
		}

		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		select {
		case active <- struct{}{}:
			defer func() { <-active }()
		case <-ctx.Done():
			http.Error(w, "article image unavailable", http.StatusBadGateway)
			return
		}
		data, contentType := fetchArticleImage(ctx, &upstream, target, referer)
		if contentType == "" {
			http.Error(w, "article image unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(data)
	})
}

func publicArticleHost(host string) bool {
	host = strings.TrimSuffix(host, ".")
	dot := strings.LastIndexByte(host, '.')
	if dot < 1 {
		return false
	}
	_, icann := publicsuffix.PublicSuffix(strings.ToLower(host[dot+1:]))
	return icann
}

func imageWebURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil
	}
	u.Fragment = ""
	return u
}

func setImageReferer(req *http.Request, referer string) {
	req.Header.Del("Referer")
	if referer != "" && (req.URL.Scheme == "https" || strings.HasPrefix(referer, "http:")) {
		req.Header.Set("Referer", referer)
	}
}

func fetchArticleImage(ctx context.Context, client *http.Client, target *url.URL, referer string) ([]byte, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, ""
	}
	req.Header.Set("Accept", "image/avif,image/webp,image/png,image/jpeg,image/gif,image/*;q=0.8,*/*;q=0.5")
	req.Header.Set("User-Agent", "LiteRSS/"+version.Version+" (+https://github.com/Mistakey/LiteRSS)")
	resp, err := client.Do(req)
	if err != nil {
		return nil, ""
	}
	if resp.StatusCode == http.StatusForbidden && referer != "" {
		retry := req.Clone(ctx)
		if resp.Request != nil && resp.Request.URL != nil {
			retry.URL, retry.Host = resp.Request.URL, resp.Request.URL.Host
		}
		setImageReferer(retry, referer)
		if retry.Header.Get("Referer") != "" {
			resp.Body.Close()
			resp, err = client.Do(retry)
			if err != nil {
				return nil, ""
			}
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxArticleImageBytes {
		return nil, ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArticleImageBytes+1))
	if err != nil || len(data) > maxArticleImageBytes {
		return nil, ""
	}
	return data, rasterMediaType(data)
}

func rasterMediaType(data []byte) string {
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		switch string(data[8:12]) {
		case "avif", "avis":
			return "image/avif"
		}
	}
	switch kind := http.DetectContentType(data); kind {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/bmp", "image/x-icon",
		"image/tiff", "image/avif":
		return kind
	default:
		return ""
	}
}
