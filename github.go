package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func parseKey(data []byte) (*rsa.PrivateKey, error) {
	b, _ := pem.Decode(data)
	if b == nil {
		return nil, errors.New("invalid PEM")
	}
	if k, e := x509.ParsePKCS1PrivateKey(b.Bytes); e == nil {
		return k, nil
	}
	v, e := x509.ParsePKCS8PrivateKey(b.Bytes)
	if e != nil {
		return nil, e
	}
	k, ok := v.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("expected RSA key")
	}
	return k, nil
}
func (s *Service) jwt() (string, error) {
	enc := base64.RawURLEncoding.EncodeToString
	now := time.Now().Unix()
	msg := enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc([]byte(fmt.Sprintf(`{"iss":"%s","iat":%d,"exp":%d}`, s.app, now-60, now+540)))
	h := sha256.Sum256([]byte(msg))
	sig, e := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, h[:])
	return msg + "." + enc(sig), e
}

type object = map[string]any
type github struct{ repo, token string }

var notFound = errors.New("GitHub: 404")

var client = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (g github) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, e := json.Marshal(in)
		if e != nil {
			return e
		}
		body = bytes.NewReader(b)
	}
	if g.repo != "" {
		path = "/repos/" + g.repo + path
	}
	req, e := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, body)
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	res, e := client.Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if res.StatusCode == 404 {
		return notFound
	}
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("GitHub %s: %d", method, res.StatusCode)
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out)
	}
	return nil
}
func (s *Service) login(ctx context.Context, repo string) (github, error) {
	return s.loginPermissions(ctx, repo, nil)
}
func (s *Service) loginPermissions(ctx context.Context, repo string, permissions object) (github, error) {
	jwt, e := s.jwt()
	if e != nil {
		return github{}, e
	}
	g := github{token: jwt}
	var r struct{ Token string }
	payload := object{"repositories": []string{strings.Split(repo, "/")[1]}}
	if permissions != nil {
		payload["permissions"] = permissions
	}
	e = g.call(ctx, "POST", fmt.Sprintf("/app/installations/%d/access_tokens", s.Repos[repo].Installation), payload, &r)
	if e == nil && r.Token == "" {
		e = errors.New("empty installation token")
	}
	return github{repo, r.Token}, e
}

type Snapshot struct {
	Num                                int
	Head, Base, Branch, Target, Source string
	Ready                              bool
}
type side struct {
	SHA, Ref string
	Repo     struct {
		Full string `json:"full_name"`
	}
}

func (g github) current(ctx context.Context, n int, p Policy) (Snapshot, error) {
	var r struct {
		Head, Base side
		State      string
		Draft      *bool
		Number     int
	}
	e := g.call(ctx, "GET", fmt.Sprintf("/pulls/%d", n), nil, &r)
	if e != nil {
		return Snapshot{}, e
	}
	if r.Number != n || !sha.MatchString(r.Head.SHA) || r.Base.Repo.Full != g.repo || r.Draft == nil {
		return Snapshot{}, errors.New("invalid PR response")
	}
	s := Snapshot{n, r.Head.SHA, r.Base.SHA, r.Head.Ref, r.Base.Ref, r.Head.Repo.Full, r.State == "open" && !*r.Draft && r.Base.Ref == p.Target && !strings.HasPrefix(r.Head.Ref, "doov/")}
	if !s.Ready {
		return s, nil
	}
	if !validRef(p.Target) {
		return Snapshot{}, errors.New("invalid target branch")
	}
	var ref struct {
		Ref    string
		Object struct{ Type, SHA string }
	}
	e = g.call(ctx, "GET", "/git/ref/heads/"+p.Target, nil, &ref)
	if e != nil {
		return Snapshot{}, e
	}
	if ref.Ref != "refs/heads/"+p.Target || ref.Object.Type != "commit" || !sha.MatchString(ref.Object.SHA) || ref.Object.SHA == absent {
		return Snapshot{}, errors.New("invalid target ref response")
	}
	s.Base = ref.Object.SHA
	return s, nil
}
func (g github) authorized(ctx context.Context, user string) (bool, error) {
	var r struct {
		Permission string
		Role       string `json:"role_name"`
	}
	e := g.call(ctx, "GET", "/collaborators/"+url.PathEscape(user)+"/permission", nil, &r)
	return r.Permission == "admin" || r.Role == "maintain" || r.Permission == "maintain", e
}
func (g github) createReview(ctx context.Context, head, external string) (checkRun, error) {
	var r checkRun
	e := g.call(ctx, "POST", "/check-runs", object{"name": "doov/review", "status": "in_progress",
		"head_sha": head, "external_id": external}, &r)
	return r, e
}

func (t *task) complete(head string, id int64, status, text string) error {
	if id <= 0 {
		return errors.New("missing check id")
	}
	conclusion := "failure"
	if status == "OK" {
		conclusion = "success"
	}
	var r checkRun
	e := t.gh.call(t.Context, "PATCH", fmt.Sprintf("/check-runs/%d", id), object{"name": "doov/review", "status": "completed",
		"conclusion": conclusion, "output": object{"title": status, "summary": text}}, &r)
	if e != nil {
		return e
	}
	if r.ID != id || r.Name != "doov/review" || fmt.Sprint(r.App.ID) != t.s.app || r.Head != head ||
		r.Status != "completed" || r.Conclusion != conclusion {
		return errors.New("unexpected check completion")
	}
	return nil
}

// Reconcile only Doov labels; never replace unrelated labels.
func (g github) labels(ctx context.Context, n int, status string) error {
	want := map[string]string{"OK": "ok", "merged": "ok", "MUST_FIX": "must-fix", "repair": "must-fix", "verify": "must-fix", "pushed": "must-fix", "conflict": "must-fix", "HUMAN_NEEDED": "human-needed", "investigate": "human-needed"}[status]
	path := fmt.Sprintf("/issues/%d/labels", n)
	for _, label := range []string{"ok", "must-fix", "human-needed"} {
		if label == want {
			continue
		}
		if e := g.call(ctx, "DELETE", path+"/doov:"+label, nil, nil); e != nil && !errors.Is(e, notFound) {
			return e
		}
	}
	if want == "" {
		return nil
	}
	return g.call(ctx, "POST", path, object{"labels": []string{"doov:" + want}}, nil)
}

type checkRun struct {
	ID                       int64
	Name, Status, Conclusion string
	App                      struct{ ID int64 }
	Head                     string `json:"head_sha"`
	External                 string `json:"external_id"`
}

// The latest list must identify exactly one review by our app on this SHA.
func latestReview(runs []checkRun, app, head string) (checkRun, bool) {
	var found checkRun
	for _, r := range runs {
		if r.Name != "doov/review" || fmt.Sprint(r.App.ID) != app {
			continue
		}
		if found.ID != 0 || r.ID <= 0 || r.Head != head {
			return checkRun{}, false
		}
		found = r
	}
	return found, found.ID > 0
}

func evaluate(h string, required []Gate, runs []checkRun) string {
	result := "pass"
	for _, g := range required {
		found := false
		for _, r := range runs {
			if r.Name != g.Name || r.App.ID != g.App || r.Head != h {
				continue
			}
			if found {
				return "fail"
			}
			found = true
			if r.Status != "completed" {
				result = "wait"
			} else if r.Conclusion != "success" {
				return "fail"
			}
		}
		if !found {
			result = "wait"
		}
	}
	return result
}
func (g github) gates(ctx context.Context, h string, required []Gate) (string, error) {
	if len(required) == 0 {
		return "pass", nil
	}
	runs, e := g.latest(ctx, h)
	if e != nil {
		return "", e
	}
	if runs == nil {
		return "fail", nil
	}
	return evaluate(h, required, runs), nil
}
func (g github) latest(ctx context.Context, h string) ([]checkRun, error) {
	var r struct {
		Runs  []checkRun `json:"check_runs"`
		Count int        `json:"total_count"`
	}
	e := g.call(ctx, "GET", "/commits/"+h+"/check-runs?filter=latest&per_page=100", nil, &r)
	if e != nil {
		return nil, e
	}
	if r.Count != len(r.Runs) {
		return nil, nil
	}
	return r.Runs, nil
}
