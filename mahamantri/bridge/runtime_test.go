package bridge

import (
	"net/http"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// A task's model and effort are stored, given at every start of its worker,
// changed by the main from the next start, and cleared with "default".
func TestAWorkerStartsWithItsTasksModelAndEffort(t *testing.T) {
	r := newRig(t)
	r.tick()
	main := r.attach(MainAgent)
	code, out := main.do("POST", "/v1/dispatch", map[string]any{"brief": "audit", "model": "claude-opus-5-6", "effort": "xhigh"})
	if code != http.StatusOK || out["model"] != "claude-opus-5-6" || out["effort"] != "xhigh" {
		t.Fatalf("dispatch: %d %v", code, out)
	}
	task, w := out["id"].(string), out["agent"].(string)
	_, plain := main.do("POST", "/v1/dispatch", map[string]any{"brief": "notes"})
	other := plain["agent"].(string)

	launchedWith := func(name, model, effort string) {
		t.Helper()
		a, ok := r.l.agents[name]
		if !ok || a.Model != model || a.Effort != effort {
			t.Errorf("%s: launched %v with %q %q, want %q %q", name, ok, a.Model, a.Effort, model, effort)
		}
	}
	// restart stops the worker; a message then starts it again.
	restart := func() {
		t.Helper()
		if code, out := main.do("POST", "/v1/agents/"+w+"/stop", nil); code != http.StatusOK {
			t.Fatalf("stop: %d %v", code, out)
		}
		if code, out := main.do("POST", "/v1/message", map[string]any{"to": w, "body": "go on"}); code != http.StatusOK {
			t.Fatalf("message: %d %v", code, out)
		}
		r.tick()
	}
	r.tick()
	launchedWith("samrajya-"+w+"-g1", "claude-opus-5-6", "xhigh")
	launchedWith("samrajya-"+other+"-g1", "", "")
	launchedWith("samrajya-main-g1", "", "")

	restart()
	launchedWith("samrajya-"+w+"-g2", "claude-opus-5-6", "xhigh")

	if code, out := main.do("POST", "/v1/tasks/"+task, map[string]any{"effort": "max"}); code != http.StatusOK || out["effort"] != "max" || out["model"] != "claude-opus-5-6" {
		t.Fatalf("update: %d %v", code, out)
	}
	if a := mustAgent(t, r, w); a.Effort != "xhigh" {
		t.Errorf("the running session shows effort %q before its next start", a.Effort)
	}
	restart()
	launchedWith("samrajya-"+w+"-g3", "claude-opus-5-6", "max")

	main.do("POST", "/v1/tasks/"+task, map[string]any{"model": "default", "effort": "default"})
	restart()
	launchedWith("samrajya-"+w+"-g4", "", "")
}

func TestOnlyTheMainSetsAWorkersModelAndEffort(t *testing.T) {
	r := newRig(t)
	w := r.ping("ENG-1", "c1")
	r.tick()
	r.attach(MainAgent)
	c := r.attach(w)
	task := mustAgent(t, r, w).TaskID
	if code, _ := c.do("POST", "/v1/tasks/"+task, map[string]any{"effort": "max"}); code != http.StatusForbidden {
		t.Errorf("worker setting its effort: %d", code)
	}
	if got, _ := r.s.Store.Task(task); got.Effort != "" {
		t.Errorf("effort %q", got.Effort)
	}
}

func TestUnknownModelsAndEffortsAreRefused(t *testing.T) {
	s, _ := openStore(t)
	for _, c := range []struct{ model, effort, want string }{
		{"", "ultra", "low, medium, high, xhigh, max"},
		{"", "XHIGH", "low, medium, high, xhigh, max"},
		{"gpt-5", "", "fable, opus, sonnet, haiku"},
		{"opus-5.6", "", "fable, opus, sonnet, haiku"},
		{"--resume", "", "fable, opus, sonnet, haiku"},
	} {
		if _, err := s.Dispatch(NewTask{Model: c.model, Effort: c.effort}, "", false, "x"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("dispatch with %q %q: %v", c.model, c.effort, err)
		}
	}
	if all, _ := s.Tasks(true); len(all) != 0 {
		t.Errorf("a refused dispatch left %v", all)
	}
	for _, m := range []string{"fable", "opus", "sonnet[1m]", "haiku", "claude-opus-5-6", "claude-haiku-4-5-20251001"} {
		task, err := s.Dispatch(NewTask{Model: m}, "", false, "x")
		if err != nil || task.Model != m {
			t.Errorf("%s: %v %q", m, err, task.Model)
		}
		if _, err := s.UpdateTask(task.ID, TaskUpdate{Status: Working, Effort: "huge"}); err == nil {
			t.Error("update took an unknown effort")
		}
		if got, _ := s.Task(task.ID); got.Status != Queued {
			t.Errorf("a refused update changed the task: %s", got.Status)
		}
	}
}

// Work dispatched into a conversation that has a worker lands on its task,
// and takes a given model and effort along; without them they stay.
func TestADispatchToAnExistingTaskSetsItsModelAndEffort(t *testing.T) {
	s, _ := openStore(t)
	first, err := s.Dispatch(NewTask{Title: "Audit"}, "linear:u1", true, "x")
	if err != nil {
		t.Fatal(err)
	}
	s.Dispatch(NewTask{Model: "opus", Effort: "xhigh"}, "linear:u1", true, "again")
	s.Dispatch(NewTask{}, "linear:u1", true, "and again")
	if got, _ := s.Task(first.ID); got.Model != "opus" || got.Effort != "xhigh" {
		t.Errorf("task has %q %q", got.Model, got.Effort)
	}
}

// Tasks stored before there were these fields load and launch as ever, and
// tasks without them are stored as an older release would.
func TestTasksWithoutModelAndEffortStillLoad(t *testing.T) {
	s, path := openStore(t)
	s.EnsureMain()
	task, err := s.Dispatch(NewTask{Title: "Old"}, "", false, "x")
	if err != nil {
		t.Fatal(err)
	}
	old := `{"id":"` + task.ID + `","title":"Old","status":"working","agent":"` + task.Agent + `","createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"}`
	s.db.Update(func(tx *bolt.Tx) error {
		if raw := string(tx.Bucket(bTasks).Get([]byte(task.ID))); strings.Contains(raw, "model") || strings.Contains(raw, "effort") {
			t.Errorf("stored %s", raw)
		}
		return tx.Bucket(bTasks).Put([]byte(task.ID), []byte(old))
	})
	s.Close()
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if got, err := again.Task(task.ID); err != nil || got.Title != "Old" || got.Model != "" || got.Effort != "" {
		t.Errorf("task %+v %v", got, err)
	}
	if a, err := again.Launching(task.Agent, "samrajya"); err != nil || a.Model != "" || a.Effort != "" {
		t.Errorf("launch %+v %v", a, err)
	}
}
