package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testNode   = "node1"
	testHandle = "11111111-2222-3333-4444-555555555555"
	logsHandle = "66666666-2222-3333-4444-555555555555" // of the claim "logs"
	testPlugin = "/var/lib/kubelet/plugins/kubernetes.io/csi/io.openebs.csi-mayastor"
)

// world is a node (mount table, sysfs) plus a cluster API and a storage API, all in memory or a temporary folder.
type world struct {
	t           *testing.T
	m           *medic
	clock       time.Time
	pods        []map[string]any
	deleted     []string
	status      string            // of the volume in the storage API
	lease       map[string]any    // nil: not there yet
	leaseTaken  bool              // another node creates it first
	instances   int               // of the database cluster "db", its primary is db-1
	repl        map[string]string // metrics page of an instance
	dev         string
	logsDev     string
	taints      []map[string]any // of the node
	nodeVersion int
	nodeWrites  int
	conflicts   int  // refuse so many writes to the node
	noTaint     bool // refuse all of them
}

func testPod(name, node, claim string, labels map[string]string, ready bool) map[string]any {
	st := "False"
	if ready {
		st = "True"
	}
	return map[string]any{
		"metadata": map[string]any{"name": name, "namespace": "app", "uid": "uid-" + name, "labels": labels,
			"ownerReferences": []any{map[string]any{"kind": "StatefulSet", "controller": true}}},
		"spec":   map[string]any{"nodeName": node, "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": claim}}}},
		"status": map[string]any{"phase": "Running", "conditions": []any{map[string]any{"type": "Ready", "status": st}}},
	}
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	w := &world{t: t, clock: time.Date(2026, 12, 27, 12, 42, 0, 0, time.UTC), status: "Online", taints: []map[string]any{foreignTaint},
		lease: map[string]any{"metadata": map[string]any{"name": leaseName, "resourceVersion": "1"}, "spec": map[string]any{}}}
	blocks := filepath.Join(dir, "sys", "dev", "block")
	if err := os.MkdirAll(filepath.Join(blocks, "179:0"), 0o755); err != nil {
		t.Fatal(err)
	}
	w.dev = filepath.Join(blocks, "259:7")
	if err := os.Mkdir(w.dev, 0o755); err != nil {
		t.Fatal(err)
	}
	w.logsDev = filepath.Join(blocks, "259:8")
	if err := os.Mkdir(w.logsDev, 0o755); err != nil {
		t.Fatal(err)
	}
	table := fmt.Sprintf("30 1 179:2 / / rw - ext4 /dev/root rw\n"+
		"90 30 259:7 / %[1]s/%[2]s/globalmount rw,relatime shared:1 - ext4 /dev/nvme5n1 rw\n"+
		"91 30 259:7 / /var/lib/kubelet/pods/x/volumes/kubernetes.io~csi/pvc-1/mount rw - ext4 /dev/nvme5n1 rw\n"+
		"92 30 0:55 / %[1]s/%[3]s/globalmount rw - nfs srv:/x rw\n"+
		"93 30 259:8 / %[1]s/%[4]s/globalmount rw - ext4 /dev/nvme6n1 rw\n", testPlugin, volumeHash(testHandle), volumeHash("nfs"), volumeHash(logsHandle))
	info := filepath.Join(dir, "mountinfo")
	if err := os.WriteFile(info, []byte(table), 0o644); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(w.serve))
	t.Cleanup(api.Close)
	w.m = &medic{cfg: config{node: testNode, namespace: "openebs", mountinfo: info, sysDir: filepath.Join(dir, "sys"), pluginDir: testPlugin,
		driver: "io.openebs.csi-mayastor", storageAPI: api.URL, act: true, deadFor: time.Minute, turn: time.Minute,
		retryAfter: 10 * time.Minute, maxLag: 30 * time.Second, maxDead: 6, maxAttempts: 3},
		kube: &kube{base: api.URL, http: api.Client()}, http: api.Client(), metricsURL: func(p pod) string { return api.URL + "/metrics/" + p.Meta.Name }, now: func() time.Time { return w.clock },
		dead: map[string]*volumeState{}, stats: &stats{}}
	return w
}

func (w *world) serve(rw http.ResponseWriter, r *http.Request) {
	reply := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
	switch p := r.URL.Path; {
	case p == "/api/v1/persistentvolumes":
		pv := func(name, claim, handle string) any {
			return map[string]any{"metadata": map[string]any{"name": name}, "spec": map[string]any{
				"claimRef": map[string]any{"namespace": "app", "name": claim},
				"csi":      map[string]any{"driver": "io.openebs.csi-mayastor", "volumeHandle": handle}}}
		}
		reply(map[string]any{"items": []any{pv("pvc-1", "data", testHandle), pv("pvc-2", "logs", logsHandle)}})
	case p == "/v0/volumes/"+testHandle, p == "/v0/volumes/"+logsHandle:
		reply(map[string]any{"state": map[string]any{"status": w.status}})
	case p == "/api/v1/namespaces/app/pods":
		var out []any
		node, _ := strings.CutPrefix(r.URL.Query().Get("fieldSelector"), "spec.nodeName=")
		for _, x := range w.pods {
			if node == "" || x["spec"].(map[string]any)["nodeName"] == node {
				out = append(out, x)
			}
		}
		reply(map[string]any{"items": out})
	case strings.HasPrefix(p, "/api/v1/namespaces/app/pods/") && r.Method == http.MethodDelete:
		var in struct {
			Pre   struct{ UID string } `json:"preconditions"`
			Grace *int                 `json:"gracePeriodSeconds"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		name := filepath.Base(p)
		if in.Pre.UID != "uid-"+name || in.Grace != nil {
			w.t.Errorf("delete of %s: uid %q, grace %v", name, in.Pre.UID, in.Grace)
		}
		w.deleted = append(w.deleted, name)
	case p == "/api/v1/nodes/"+testNode && r.Method == http.MethodGet:
		reply(map[string]any{"metadata": map[string]any{"name": testNode, "resourceVersion": fmt.Sprint(w.nodeVersion)}, "spec": map[string]any{"taints": w.taints}})
	case p == "/api/v1/nodes/"+testNode && r.Method == http.MethodPatch: // like the API: the list is replaced as a whole
		var in struct {
			Meta meta `json:"metadata"`
			Spec struct {
				Taints []map[string]any `json:"taints"`
			} `json:"spec"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if r.Header.Get("Content-Type") != "application/merge-patch+json" {
			w.t.Error(r.Header.Get("Content-Type"))
		}
		w.nodeWrites++
		switch {
		case w.noTaint:
			rw.WriteHeader(http.StatusForbidden)
			return
		case w.conflicts > 0:
			w.conflicts--
			w.nodeVersion++
			rw.WriteHeader(http.StatusConflict)
			return
		case in.Meta.ResourceVersion != fmt.Sprint(w.nodeVersion):
			w.t.Error("write without the version that was read")
		}
		w.taints = in.Spec.Taints
		w.nodeVersion++
		reply(map[string]any{})
	case p == "/apis/coordination.k8s.io/v1/namespaces/openebs/leases/"+leaseName:
		if w.lease == nil {
			rw.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Method == http.MethodPut {
			w.lease = nil
			_ = json.NewDecoder(r.Body).Decode(&w.lease)
		}
		reply(w.lease)
	case p == "/apis/coordination.k8s.io/v1/namespaces/openebs/leases" && r.Method == http.MethodPost:
		if w.leaseTaken {
			rw.WriteHeader(http.StatusConflict)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&w.lease)
		reply(w.lease)
	case p == "/apis/postgresql.cnpg.io/v1/namespaces/app/clusters/db":
		reply(map[string]any{"spec": map[string]any{"instances": w.instances}, "status": map[string]any{"currentPrimary": "db-1"}})
	case strings.HasPrefix(p, "/metrics/"):
		page, ok := w.repl[filepath.Base(p)]
		if !ok {
			rw.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = io.WriteString(rw, page)
	default:
		w.t.Errorf("unexpected %s %s", r.Method, p)
		rw.WriteHeader(http.StatusNotFound)
	}
}

func (w *world) loseDevice() {
	if err := os.Remove(w.dev); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) round(after time.Duration, want ...string) {
	w.t.Helper()
	w.clock = w.clock.Add(after)
	w.deleted = nil
	if err := w.m.check(context.Background()); err != nil {
		w.t.Fatal(err)
	}
	if !slices.Equal(w.deleted, want) {
		w.t.Fatalf("deleted %v, want %v (state %v)", w.deleted, want, w.verdict())
	}
}

func (w *world) verdict() string {
	if st := w.m.dead[volumeHash(testHandle)]; st != nil {
		return st.verdict
	}
	return "alive"
}

func TestHealthyVolumeIsLeftAlone(t *testing.T) {
	w := newWorld(t)
	w.pods = append(w.pods, testPod("a", testNode, "data", nil, false)) // not ready, but the device is there
	w.round(0)
	w.round(time.Hour)
}

func TestRecreatesAllUsersOnThisNode(t *testing.T) {
	w := newWorld(t)
	w.pods = append(w.pods, testPod("app", testNode, "data", nil, true), testPod("web", testNode, "data", nil, true),
		testPod("other-claim", testNode, "logs", nil, true), testPod("other-node", "node2", "data", nil, true))
	w.loseDevice()
	w.round(0) // not sure yet
	w.round(time.Minute, "app", "web")
	w.round(30 * time.Second) // no second try at once
	w.round(10*time.Minute, "app", "web")
	w.round(10*time.Minute, "app", "web")
	w.round(10 * time.Minute)
	if !strings.HasPrefix(w.verdict(), "gave up") || w.m.stats.stuck != 1 {
		t.Fatal(w.verdict(), w.m.stats.stuck)
	}
}

var foreignTaint = map[string]any{"key": "small-disk", "value": "true", "effect": "PreferNoSchedule"}

// tainted tells whether the node is closed; the taint of somebody else always has to be there as it was.
func (w *world) tainted() bool {
	w.t.Helper()
	if len(w.taints) == 0 || !maps.Equal(w.taints[0], foreignTaint) || len(w.taints) > 2 {
		w.t.Fatal("another taint was changed:", w.taints)
	}
	return len(w.taints) == 2 && w.taints[1]["key"] == taintKey && w.taints[1]["effect"] == "NoSchedule"
}

func deploymentPod(name string) map[string]any {
	p := testPod(name, testNode, "data", nil, true)
	p["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"kind": "ReplicaSet", "controller": true}}
	return p
}

func TestKeepsTheNextPodAwayUntilTheMountIsGone(t *testing.T) {
	w := newWorld(t)
	closed := func(want bool) {
		t.Helper()
		if w.tainted() != want || w.m.closed != want {
			t.Fatalf("taints %v, closed %v, want %v", w.taints, w.m.closed, want)
		}
	}
	w.pods = append(w.pods, deploymentPod("app"))
	w.conflicts = 2
	w.loseDevice()
	w.round(0)
	w.round(time.Minute, "app")
	closed(true)
	w.round(closedPace)
	closed(true) // the old pod is still stopping
	if err := os.Mkdir(w.dev, 0o755); err != nil {
		t.Fatal(err)
	}
	w.round(closedPace)
	closed(false)
	// a mount that does not go away closes the node only for a while
	w.loseDevice()
	w.round(0)
	w.round(time.Minute, "app")
	w.round(maxClosed - time.Second)
	closed(true)
	w.round(time.Second)
	closed(false)
	// at the end of the service at once
	w.round(10*time.Minute, "app")
	closed(true)
	if err := w.m.reopen(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	closed(false)
}

// Both volumes of a pod die together: the next pod may not come while one of the dead mounts is left.
func TestNodeStaysClosedForAllVolumesOfThePod(t *testing.T) {
	w := newWorld(t)
	p := deploymentPod("app")
	spec := p["spec"].(map[string]any)
	spec["volumes"] = append(spec["volumes"].([]any), map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "logs"}})
	w.pods = append(w.pods, p)
	w.loseDevice()
	if err := os.Remove(w.logsDev); err != nil {
		t.Fatal(err)
	}
	w.round(0)
	w.round(time.Minute, "app")
	w.pods = nil
	for _, dev := range []string{w.dev, w.logsDev} {
		w.round(closedPace)
		if !w.tainted() {
			t.Fatal("open while a dead mount is left")
		}
		if err := os.Mkdir(dev, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w.round(closedPace)
	if w.tainted() {
		t.Fatal("still closed")
	}
}

// A process that hangs on the dead device keeps its pod: report it, delete nothing, use up no attempt.
func TestPodThatDoesNotStopNeedsAPerson(t *testing.T) {
	w := newWorld(t)
	w.pods = append(w.pods, deploymentPod("app"))
	w.loseDevice()
	w.round(0)
	w.round(time.Minute, "app")
	w.pods[0]["metadata"].(map[string]any)["deletionTimestamp"] = w.clock.Add(30 * time.Second).Format(time.RFC3339)
	w.pods = append(w.pods, deploymentPod("next"))
	w.round(11 * time.Minute)
	w.round(time.Hour)
	st := w.m.dead[volumeHash(testHandle)]
	if st.verdict != "pod app does not stop, needs a person" || w.m.stats.stuck != 1 || st.attempts != 1 || w.tainted() {
		t.Fatal(st.verdict, w.m.stats.stuck, st.attempts, w.taints)
	}
}

func TestNodeStaysOpenForAStatefulSet(t *testing.T) {
	w := newWorld(t)
	w.pods = append(w.pods, testPod("app", testNode, "data", nil, true))
	w.noTaint = true // not even asked
	w.loseDevice()
	w.round(0)
	w.round(time.Minute, "app")
}

func TestStartRemovesALeftTaint(t *testing.T) {
	w := newWorld(t)
	w.taints, w.m.closed = append(w.taints, map[string]any{"key": taintKey, "effect": "NoSchedule"}), true
	w.round(0)
	if w.tainted() || w.m.closed {
		t.Fatal(w.taints, w.m.closed)
	}
	w.nodeWrites, w.m.closed = 0, true
	w.round(0)
	if w.nodeWrites != 0 || w.m.closed {
		t.Fatal("a node without the taint is not written to", w.nodeWrites)
	}
}

func TestNothingIsDeletedWhenTheNodeCannotBeClosed(t *testing.T) {
	w := newWorld(t)
	w.pods = append(w.pods, deploymentPod("app"))
	w.noTaint = true
	w.loseDevice()
	w.round(0)
	w.round(time.Minute)
	if w.verdict() != "error" || w.m.dead[volumeHash(testHandle)].attempts != 0 {
		t.Fatal(w.verdict())
	}
}

func TestWaitsForStorage(t *testing.T) {
	w := newWorld(t)
	w.pods = append(w.pods, testPod("app", testNode, "data", nil, true))
	w.status = "Unknown"
	w.loseDevice()
	w.round(0)
	w.round(time.Hour)
	w.status = "Degraded"
	w.round(time.Minute, "app")
}

func TestGuards(t *testing.T) {
	set := func(p map[string]any, k string, v any) map[string]any {
		p["metadata"].(map[string]any)[k] = v
		return p
	}
	for name, c := range map[string]struct {
		prep func(*world)
		want string
	}{
		"report only": {func(w *world) { w.m.cfg.act = false }, "would recreate"},
		"namespace":   {func(w *world) { w.m.cfg.reportOnly = []string{"app"} }, "would recreate"},
		"too many":    {func(w *world) { w.m.cfg.maxDead = 0 }, "too many"},
		"annotation":  {func(w *world) { set(w.pods[0], "annotations", map[string]string{ignoreAnnotation: "true"}) }, "ignored"},
		"bare pod":    {func(w *world) { set(w.pods[0], "ownerReferences", nil) }, "pod app has no controller"},
		"deleting":    {func(w *world) { set(w.pods[0], "deletionTimestamp", w.clock.Add(time.Minute).Format(time.RFC3339)) }, "pod app is being deleted"},
		"turn": {func(w *world) {
			w.lease["spec"] = map[string]any{"renewTime": w.clock.Add(50 * time.Second).Format(microTime), "leaseDurationSeconds": 60}
		}, "waiting for its turn"},
		"turn lost at creation": {func(w *world) { w.lease, w.leaseTaken = nil, true }, "waiting for its turn"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.pods = append(w.pods, testPod("app", testNode, "data", nil, true))
			c.prep(w)
			w.loseDevice()
			w.round(0)
			w.round(time.Minute)
			if !strings.HasPrefix(w.verdict(), c.want) {
				t.Fatalf("verdict %q, want %q", w.verdict(), c.want)
			}
		})
	}
}

// Without sysfs every volume would look dead: the round has to fail instead.
func TestEmptySysfsIsAnError(t *testing.T) {
	w := newWorld(t)
	w.m.cfg.sysDir = t.TempDir()
	if err := w.m.check(context.Background()); err == nil || len(w.m.dead) != 0 {
		t.Fatal("no error without sysfs")
	}
}

func TestCreatesMissingLease(t *testing.T) {
	w := newWorld(t)
	w.lease = nil
	w.pods = append(w.pods, testPod("app", testNode, "data", nil, true))
	w.loseDevice()
	w.round(0)
	w.round(time.Minute, "app")
	if w.lease == nil {
		t.Fatal("no lease was created")
	}
	if got := w.lease["metadata"].(map[string]any)["name"]; got != leaseName {
		t.Fatalf("lease name %v", got)
	}
}
