package github

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestPullRequestsByHead(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/repos/acme/api/pulls" || q.Get("head") != "acme:api-down-05-06-14h-12m" || q.Get("state") != "all" {
			t.Errorf("request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		w.Write([]byte(`[{"number":7,"title":"fix: x","state":"closed","draft":true,"html_url":"https://github.com/acme/api/pull/7",
			"head":{"ref":"api-down-05-06-14h-12m","sha":"abc"}}]`))
	})
	prs, err := c.PullRequestsByHead(context.Background(), "acme/api", "api-down-05-06-14h-12m")
	if err != nil || len(prs) != 1 || prs[0].Number != 7 || prs[0].State != "closed" || !prs[0].Draft || prs[0].Head.Ref != "api-down-05-06-14h-12m" {
		t.Errorf("prs %+v, %v", prs, err)
	}
	if _, err := c.PullRequestsByHead(context.Background(), "acme", "x"); err == nil {
		t.Error("a repo without an owner was accepted")
	}
}

func TestOpenPullRequests(t *testing.T) {
	pages := 0
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		pages++
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if r.URL.Query().Get("state") != "open" {
			t.Errorf("state %s", r.URL.Query().Get("state"))
		}
		n := 100
		if page == 3 {
			n = 7
		}
		var items []string
		for i := range n {
			items = append(items, fmt.Sprintf(`{"number":%d,"head":{"ref":"b%d"}}`, page*1000+i, page*1000+i))
		}
		w.Write([]byte("[" + strings.Join(items, ",") + "]"))
	})
	prs, err := c.OpenPullRequests(context.Background(), "acme/api", 1000)
	if err != nil || len(prs) != 207 || pages != 3 {
		t.Errorf("%d prs in %d pages, %v", len(prs), pages, err)
	}
	// More than the cap is an error, never a partial list.
	if _, err := c.OpenPullRequests(context.Background(), "acme/api", 150); err == nil {
		t.Error("a list over the cap came back")
	}
	// A failed page is an error.
	bad := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"boom"}`, http.StatusBadGateway)
	})
	if prs, err := bad.OpenPullRequests(context.Background(), "acme/api", 1000); err == nil || prs != nil {
		t.Errorf("a failed read gave %v, %v", prs, err)
	}
}

func TestBranchHead(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/repos/acme/api/branches/fix/api-down":
			w.Write([]byte(`{"name":"fix/api-down","commit":{"sha":"0123456789abcdef0123456789abcdef01234567"}}`))
		case "/repos/acme/api/branches/gone":
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"message":"Branch not found"}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"message":"boom"}`))
		}
	})
	ctx := context.Background()
	if sha, found, err := c.BranchHead(ctx, "acme/api", "fix/api-down"); err != nil || !found || sha != "0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("existing: %q %v %v", sha, found, err)
	}
	if sha, found, err := c.BranchHead(ctx, "acme/api", "gone"); err != nil || found || sha != "" {
		t.Errorf("absent: %q %v %v", sha, found, err)
	}
	if _, found, err := c.BranchHead(ctx, "acme/api", "broken"); err == nil || found {
		t.Errorf("a failed read: %v %v", found, err)
	}
}
