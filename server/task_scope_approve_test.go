package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestTaskScopeApproveEndpoints(t *testing.T) {
	g := newGateServer(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 10)
	task, err := g.m.CreateTaskWithOptions("scope-approve-"+suffix, "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("CreateTaskWithOptions: %v", err)
	}
	other, err := g.m.CreateTaskWithOptions("scope-other-"+suffix, "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("CreateTaskWithOptions other: %v", err)
	}
	tid, _ := strconv.ParseInt(task.ID, 10, 64)
	oid, _ := strconv.ParseInt(other.ID, 10, 64)
	t.Cleanup(func() {
		_ = g.m.pg.DeleteTask(tid)
		_ = g.m.pg.DeleteTask(oid)
	})
	as := g.m.Assets()

	compDom := "comp-" + suffix + ".test"
	compName := "ApproveCo-" + suffix
	compID, _, _, _, _, err := g.m.pg.Companies().CreateCompanyWithScope(
		compName, "",
		[]db.ScopeInput{{Kind: "domain", Value: compDom}},
		"test", true,
	)
	if err != nil {
		t.Fatalf("CreateCompanyWithScope: %v", err)
	}
	t.Cleanup(func() { _ = g.m.pg.Companies().DeleteCompany(compID) })

	rootDom := "root-" + suffix + ".test"
	subDom := "sub." + rootDom
	otherDom := "other-" + suffix + ".test"
	if _, err := as.AddAgentScope(tid, "root_domain", rootDom, "goal", "agent"); err != nil {
		t.Fatalf("AddAgentScope root: %v", err)
	}
	if _, err := as.AddAgentScope(tid, "subdomain", subDom, "goal", "agent"); err != nil {
		t.Fatalf("AddAgentScope sub: %v", err)
	}
	if _, err := as.AddAgentScope(tid, "company", compName, "goal", "agent"); err != nil {
		t.Fatalf("AddAgentScope company: %v", err)
	}
	if _, err := as.AddAgentScope(oid, "root_domain", otherDom, "goal", "agent"); err != nil {
		t.Fatalf("AddAgentScope other: %v", err)
	}

	rows, err := as.ListTaskScope(tid)
	if err != nil || len(rows) != 3 {
		t.Fatalf("ListTaskScope = %+v, err=%v", rows, err)
	}
	otherRows, err := as.ListTaskScope(oid)
	if err != nil || len(otherRows) != 1 {
		t.Fatalf("ListTaskScope other = %+v, err=%v", otherRows, err)
	}
	var rootID int64
	for _, r := range rows {
		if r.ApprovedByOperator {
			t.Fatalf("expected agent row %+v unapproved initially", r)
		}
		if r.Domain == rootDom {
			rootID = r.ID
		}
	}

	// Before operator approval, sandbox egress scope is empty.
	info0 := taskSandboxRunInfo(g.m.pg, t.TempDir(), task.ID)
	if len(info0.ScopeDomains) != 0 || len(info0.ScopeCIDRs) != 0 {
		t.Fatalf("expected empty egress before approval, got %+v", info0)
	}

	// Unauthenticated request fails closed.
	unauthReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/tasks/%s/scope/%d/approve", task.ID, rootID), nil)
	unauthRR := httptest.NewRecorder()
	g.s.Handler().ServeHTTP(unauthRR, unauthReq)
	if unauthRR.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated approve status = %d, want 401", unauthRR.Code)
	}

	// Cross-task scope row ID must 404.
	if code, _ := g.do(t, http.MethodPost, fmt.Sprintf("/api/tasks/%s/scope/%d/approve", task.ID, otherRows[0].ID), ""); code != http.StatusNotFound {
		t.Fatalf("cross-task approve status = %d, want 404", code)
	}

	// Single-row approval grants that domain only.
	code, body := g.do(t, http.MethodPost, fmt.Sprintf("/api/tasks/%s/scope/%d/approve", task.ID, rootID), "")
	if code != http.StatusOK || body["approved_by_operator"] != true {
		t.Fatalf("approve single: code=%d body=%v", code, body)
	}
	info1 := taskSandboxRunInfo(g.m.pg, t.TempDir(), task.ID)
	if !slices.Equal(info1.ScopeDomains, []string{rootDom}) {
		t.Fatalf("egress domains after single approve = %v, want [%s]", info1.ScopeDomains, rootDom)
	}

	// Approve-all promotes remaining unapproved rows (including company snapshot).
	code, body = g.do(t, http.MethodPost, fmt.Sprintf("/api/tasks/%s/scope/approve-all", task.ID), "")
	if code != http.StatusOK || body["ok"] != true || body["approved"] != float64(2) {
		t.Fatalf("approve-all: code=%d body=%v", code, body)
	}
	info2 := taskSandboxRunInfo(g.m.pg, t.TempDir(), task.ID)
	for _, want := range []string{rootDom, subDom, compDom} {
		if !slices.Contains(info2.ScopeDomains, want) {
			t.Fatalf("egress domains after approve-all missing %s: %v", want, info2.ScopeDomains)
		}
	}
}
