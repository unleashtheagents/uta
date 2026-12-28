package ghpr

import (
	"context"
	"strings"
	"testing"
)

func TestParsePRRepo(t *testing.T) {
	tests := []struct {
		url  string
		host string
		own  string
		repo string
		ok   bool
	}{
		{"https://github.com/unleashtheagents/uta/pull/142", "github.com", "unleashtheagents", "uta", true},
		{"https://ghe.example.com/acme/api/pull/7/files", "ghe.example.com", "acme", "api", true},
		{"https://github.com/unleashtheagents/uta/issues/142", "", "", "", false},
		{"https://github.com/unleashtheagents/uta/pull/notanumber", "", "", "", false},
		{"", "", "", "", false},
	}
	for _, tc := range tests {
		h, o, r, ok := ParsePRRepo(tc.url)
		if h != tc.host || o != tc.own || r != tc.repo || ok != tc.ok {
			t.Errorf("ParsePRRepo(%q) = (%q, %q, %q, %v), want (%q, %q, %q, %v)",
				tc.url, h, o, r, ok, tc.host, tc.own, tc.repo, tc.ok)
		}
	}
}

func TestReviewThreads_FiltersResolvedAndPaginates(t *testing.T) {
	const page1 = `{
		"data": {
			"repository": {
				"pullRequest": {
					"reviewThreads": {
						"pageInfo": {"hasNextPage": true, "endCursor": "cur-1"},
						"nodes": [
							{
								"id": "PRRT_resolved",
								"isResolved": true,
								"path": "internal/a.go",
								"line": 10,
								"comments": {"nodes": [{"id": "C1", "body": "already fixed", "author": {"login": "alice"}}]}
							},
							{
								"id": "PRRT_2",
								"isResolved": false,
								"path": "internal\\b.go",
								"line": 42,
								"comments": {
									"nodes": [
										{
											"id": "C2",
											"databaseId": 2002,
											"body": "guard nil receiver here",
											"diffHunk": "@@ -40,3 +40,5 @@\n+func (x *T) Foo()",
											"author": {"login": "bob"}
										},
										{
											"id": "C3",
											"databaseId": 2003,
											"body": "good catch, also return early",
											"author": {"login": "carol"}
										}
									]
								}
							}
						]
					}
				}
			}
		}
	}`
	const page2 = `{
		"data": {
			"repository": {
				"pullRequest": {
					"reviewThreads": {
						"pageInfo": {"hasNextPage": false, "endCursor": ""},
						"nodes": [
							{
								"id": "PRRT_1",
								"isResolved": false,
								"isOutdated": true,
								"path": "internal/a.go",
								"line": null,
								"originalLine": 19,
								"comments": {
									"nodes": [
										{
											"id": "C4",
											"body": "avoid allocation in hot loop",
											"diffHunk": "@@ -17,4 +17,6 @@",
											"author": null
										}
									]
								}
							}
						]
					}
				}
			}
		}
	}`

	pageCalls := 0
	run, calls := scripted(map[string]func([]string) ([]byte, error){
		"api graphql": func(args []string) ([]byte, error) {
			pageCalls++
			joined := strings.Join(args, " ")
			if pageCalls == 1 {
				if strings.Contains(joined, "after=") {
					t.Errorf("first page should not send cursor: %s", joined)
				}
				return []byte(page1), nil
			}
			if !strings.Contains(joined, "after=cur-1") {
				t.Errorf("second page missing cursor cur-1: %s", joined)
			}
			return []byte(page2), nil
		},
	})

	pr := &PR{
		Number: 142,
		URL:    "https://ghe.example.com/acme/svc/pull/142",
	}
	threads, err := (&Client{Run: run}).ReviewThreadsForPR(context.Background(), pr)
	if err != nil {
		t.Fatalf("ReviewThreadsForPR: %v", err)
	}
	if len(threads) != 2 {
		t.Fatalf("threads = %d, want 2: %+v", len(threads), threads)
	}

	firstCall := strings.Join((*calls)[0], " ")
	for _, want := range []string{"--hostname ghe.example.com", "owner=acme", "repo=svc", "number=142"} {
		if !strings.Contains(firstCall, want) {
			t.Errorf("call %q lacks %q", firstCall, want)
		}
	}

	// Sorted by path: internal/a.go first, internal/b.go second.
	t0 := threads[0]
	if t0.ID != "PRRT_1" || t0.Path != "internal/a.go" || t0.Line != 19 || !t0.IsOutdated || t0.Reviewer != "ghost" {
		t.Errorf("thread[0] = %+v", t0)
	}
	t1 := threads[1]
	if t1.ID != "PRRT_2" || t1.Path != "internal/b.go" || t1.Line != 42 || t1.Reviewer != "bob" {
		t.Errorf("thread[1] = %+v", t1)
	}
	if !strings.Contains(t1.DiffHunk, "func (x *T) Foo()") || len(t1.Comments) != 2 {
		t.Errorf("thread[1] comments/diffHunk = %+v", t1)
	}
}

func TestReviewThreads_GraphQLError(t *testing.T) {
	run, _ := scripted(map[string]func([]string) ([]byte, error){
		"api graphql": func([]string) ([]byte, error) {
			return []byte(`{"errors":[{"message":"Resource not accessible by integration"}]}`), nil
		},
	})
	_, err := (&Client{Run: run}).ReviewThreads(context.Background(), 9)
	if err == nil || !strings.Contains(err.Error(), "Resource not accessible") {
		t.Fatalf("err = %v", err)
	}
}

func TestGroupThreadsByFile(t *testing.T) {
	groups := GroupThreadsByFile([]ReviewThread{
		{ID: "t3", Path: "pkg/z.go", Line: 10},
		{ID: "t4", Path: "", Line: 0},
		{ID: "t2", Path: "pkg/a.go", Line: 30},
		{ID: "t1", Path: "pkg/a.go", Line: 5},
	})
	if len(groups) != 3 {
		t.Fatalf("groups = %d, want 3", len(groups))
	}
	if groups[0].Path != "pkg/a.go" || len(groups[0].Threads) != 2 || groups[0].Threads[0].ID != "t1" || groups[0].Threads[1].ID != "t2" {
		t.Errorf("groups[0] = %+v", groups[0])
	}
	if groups[1].Path != "pkg/z.go" || len(groups[1].Threads) != 1 {
		t.Errorf("groups[1] = %+v", groups[1])
	}
	if groups[2].Path != GeneralThreadPath {
		t.Errorf("groups[2] = %+v, want general last", groups[2])
	}
	if GroupThreadsByFile(nil) != nil {
		t.Error("empty input should return nil")
	}
}

func TestReplyToThread(t *testing.T) {
	run, calls := scripted(map[string]func([]string) ([]byte, error){
		"api graphql": func([]string) ([]byte, error) {
			return []byte(`{"data":{"addPullRequestReviewThreadReply":{"comment":{"id":"PRRC_99","url":"https://github.com/o/r/pull/7#discussion_r99"}}}}`), nil
		},
	})
	c := &Client{Run: run}
	url, err := c.ReplyToThread(context.Background(), "PRRT_42", "Addressed in abc12345.")
	if err != nil {
		t.Fatalf("ReplyToThread: %v", err)
	}
	if url != "https://github.com/o/r/pull/7#discussion_r99" {
		t.Errorf("url = %q", url)
	}
	got := strings.Join((*calls)[0], " ")
	if !strings.Contains(got, "threadId=PRRT_42") || !strings.Contains(got, "body=Addressed in abc12345.") {
		t.Errorf("call = %s", got)
	}

	if _, err := c.ReplyToThread(context.Background(), "", "hi"); err == nil {
		t.Error("empty threadID should fail")
	}
	if _, err := c.ReplyToThread(context.Background(), "PRRT_42", "   "); err == nil {
		t.Error("empty body should fail")
	}
}
