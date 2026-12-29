package nativeupdate

import (
	"fmt"
	"regexp"
)

const Workflow = ".github/workflows/native-gateway.yml"
const RepoID int64 = 1486114678
const OwnerID int64 = 212748551
const Waiting = "main 已有新提交，等待对应的 Linux 构建与验证成功。"

var FullSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)

type Build struct {
	Commit              string
	ID, Number, Attempt int64
}

func (b Build) Tag() string { return fmt.Sprintf("build-%d", b.Number) }
func (b Build) Valid() bool {
	return FullSHA.MatchString(b.Commit) && b.ID > 0 && b.Number > 0 && b.Attempt > 0
}

type repository struct {
	Name  string `json:"full_name"`
	ID    int64
	Owner struct{ ID int64 }
}

func (r repository) official() bool { return r.ID == RepoID && r.Owner.ID == OwnerID && r.Name == Repo }

// Current selects only the latest push run for this exact commit and the jobs
// from that same attempt. Never fall back to an older successful push or rerun.
func Current(head string, get func(string, any) string) (Build, string) {
	if !FullSHA.MatchString(head) {
		return Build{}, Waiting
	}
	var result struct {
		Runs []struct {
			ID                              int64
			Number                          int64  `json:"run_number"`
			Attempt                         int64  `json:"run_attempt"`
			Branch                          string `json:"head_branch"`
			SHA                             string `json:"head_sha"`
			Repository                      repository
			HeadRepo                        repository `json:"head_repository"`
			Status, Conclusion, Path, Event string
		} `json:"workflow_runs"`
	}
	if reason := get("/actions/workflows/native-gateway.yml/runs?branch=main&event=push&per_page=1&head_sha="+head, &result); reason != "" {
		return Build{}, reason
	}
	if len(result.Runs) != 1 {
		return Build{}, Waiting
	}
	run := result.Runs[0]
	b := Build{head, run.ID, run.Number, run.Attempt}
	if !b.Valid() || run.Path != Workflow || run.Event != "push" || run.Branch != "main" || run.SHA != head ||
		!run.Repository.official() || !run.HeadRepo.official() || run.Status != "completed" || run.Conclusion != "success" {
		return Build{}, Waiting
	}
	var jobs struct {
		Jobs []struct {
			RunID                    int64  `json:"run_id"`
			Attempt                  int64  `json:"run_attempt"`
			SHA                      string `json:"head_sha"`
			Name, Status, Conclusion string
		}
	}
	if reason := get(fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs?per_page=100", b.ID, b.Attempt), &jobs); reason != "" {
		return Build{}, reason
	}
	required := map[string]bool{"Build and test native gateways": true, "Publish native amd64": true, "Publish native arm64": true}
	for _, j := range jobs.Jobs {
		if !required[j.Name] || j.RunID != b.ID || j.Attempt != b.Attempt || j.SHA != head || j.Status != "completed" || j.Conclusion != "success" {
			return Build{}, Waiting
		}
		delete(required, j.Name)
	}
	if len(required) != 0 {
		return Build{}, Waiting
	}
	return b, ""
}
