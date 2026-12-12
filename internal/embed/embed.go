// Package embed turns passages into vectors for meaning-based search.
//
// Two embedders are built in:
//   - http: any endpoint that speaks the common /v1/embeddings JSON shape
//     (Voyage, Ollama, vLLM, LiteLLM and most gateways). Set
//     CROSSDEP_EMBED_URL, CROSSDEP_EMBED_MODEL and, if needed, CROSSDEP_EMBED_KEY.
//   - hash: a deterministic feature-hashing embedder that needs no network.
//     It matches shared words and word pairs, so it is lexical, not semantic;
//     it exists for tests and offline use (CROSSDEP_EMBED=hash).
//
// With neither set, search is keyword-only (FTS5) and still works.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// Embedder turns texts into vectors of one fixed length.
type Embedder interface {
	// Name identifies the embedder and model; vectors from different names
	// are never compared.
	Name() string
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// FromEnv returns the configured embedder, or nil when none is configured.
func FromEnv() (Embedder, error) {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("CROSSDEP_EMBED")))
	url := strings.TrimSpace(os.Getenv("CROSSDEP_EMBED_URL"))
	switch {
	case mode == "hash":
		return Hash{Dim: 512}, nil
	case mode == "none" || mode == "off":
		return nil, nil
	case url != "" || mode == "http":
		m := strings.TrimSpace(os.Getenv("CROSSDEP_EMBED_MODEL"))
		if url == "" || m == "" {
			return nil, errors.New("CROSSDEP_EMBED_URL and CROSSDEP_EMBED_MODEL must both be set for the http embedder")
		}
		return &HTTP{URL: url, Model: m, Key: os.Getenv("CROSSDEP_EMBED_KEY"), Client: &http.Client{Timeout: 2 * time.Minute}}, nil
	case mode != "":
		return nil, fmt.Errorf("CROSSDEP_EMBED=%q: use http, hash or none", mode)
	}
	return nil, nil
}

// --- hash ---------------------------------------------------------------------

// Hash is the offline embedder: words and word pairs hashed into Dim buckets.
type Hash struct{ Dim int }

func (h Hash) Name() string { return fmt.Sprintf("hash-%d", h.dim()) }

func (h Hash) dim() int {
	if h.Dim <= 0 {
		return 512
	}
	return h.Dim
}

var word = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// Words splits text into lower-case words, dropping very common ones.
func Words(s string) []string {
	var out []string
	for _, w := range word.FindAllString(strings.ToLower(s), -1) {
		if len(w) < 2 || stop[w] {
			continue
		}
		out = append(out, stem(w))
	}
	return out
}

// stem trims a few English endings so "payments" meets "payment".
func stem(w string) string {
	for _, suf := range []string{"ing", "es", "s", "ed"} {
		if len(w) > len(suf)+3 && strings.HasSuffix(w, suf) {
			return w[:len(w)-len(suf)]
		}
	}
	return w
}

var stop = map[string]bool{"the": true, "and": true, "for": true, "with": true, "that": true, "this": true, "from": true, "are": true, "was": true,
	"its": true, "into": true, "when": true, "which": true, "what": true, "who": true, "does": true, "do": true, "of": true, "to": true, "in": true,
	"on": true, "by": true, "or": true, "an": true, "is": true, "it": true, "as": true, "at": true, "be": true, "can": true, "any": true, "all": true,
}

func (h Hash) Embed(_ context.Context, texts []string) ([][]float32, error) {
	d := h.dim()
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, d)
		ws := Words(t)
		add := func(tok string, weight float32) {
			f := fnv.New64a()
			f.Write([]byte(tok))
			x := f.Sum64()
			sign := float32(1)
			if x>>63 == 1 {
				sign = -1
			}
			v[x%uint64(d)] += sign * weight
		}
		for j, w := range ws {
			add(w, 1)
			if j > 0 {
				add(ws[j-1]+" "+w, 0.5)
			}
		}
		Normalize(v)
		out[i] = v
	}
	return out, nil
}

// Normalize scales v to unit length in place.
func Normalize(v []float32) {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s == 0 {
		return
	}
	n := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= n
	}
}

// Cosine of two vectors of the same length (unit vectors give the dot product).
func Cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// --- http ---------------------------------------------------------------------

// HTTP calls an embeddings endpoint that takes {"model","input":[...]} and
// answers {"data":[{"index","embedding"}]}.
type HTTP struct {
	URL, Model, Key string
	Client          *http.Client
	Batch           int
}

func (h *HTTP) Name() string { return "http:" + h.Model }

func (h *HTTP) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	n := h.Batch
	if n <= 0 {
		n = 64
	}
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += n {
		j := i + n
		if j > len(texts) {
			j = len(texts)
		}
		vs, err := h.call(ctx, texts[i:j])
		if err != nil {
			return nil, err
		}
		out = append(out, vs...)
	}
	return out, nil
}

func (h *HTTP) call(ctx context.Context, texts []string) ([][]float32, error) {
	body, _ := json.Marshal(map[string]any{"model": h.Model, "input": texts})
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if h.Key != "" {
			req.Header.Set("Authorization", "Bearer "+h.Key)
		}
		c := h.Client
		if c == nil {
			c = http.DefaultClient
		}
		resp, err := c.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		resp.Body.Close()
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("embeddings endpoint answered %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("embeddings endpoint answered %d: %s", resp.StatusCode, firstLine(data))
		}
		var r struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, fmt.Errorf("embeddings answer: %w", err)
		}
		if len(r.Data) != len(texts) {
			return nil, fmt.Errorf("embeddings endpoint returned %d vectors for %d texts", len(r.Data), len(texts))
		}
		out := make([][]float32, len(texts))
		for k, d := range r.Data {
			idx := d.Index
			if idx < 0 || idx >= len(texts) || out[idx] != nil {
				idx = k
			}
			Normalize(d.Embedding)
			out[idx] = d.Embedding
		}
		return out, nil
	}
	return nil, lastErr
}

func firstLine(b []byte) string {
	s := strings.TrimSpace(string(b))
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
