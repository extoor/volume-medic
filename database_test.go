package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func page(up int, lag string) string {
	return fmt.Sprintf("# HELP x y\ncnpg_other{a=\"b\"} 1\n%s %d\n%s %s\n", receiverUp, up, replayLag, lag)
}

func TestDatabaseRules(t *testing.T) {
	const online, away = "Online", "Unknown"
	ok := page(1, "0")
	for name, c := range map[string]struct {
		dead      string // the instance on this node
		storage   string
		instances int
		ready     map[string]bool // other instances; the pooler is always there and ready
		repl      map[string]string
		want      string // "" = the pod is deleted
	}{
		// The outage of 2026-12-27: the primary has lost its disk, the storage node is still down, the replicas are fine.
		"primary, storage away":         {"db-1", away, 3, map[string]bool{"db-2": true, "db-3": true}, map[string]string{"db-2": ok, "db-3": ok}, ""},
		"primary, one replica behind":   {"db-1", online, 3, map[string]bool{"db-2": true, "db-3": true}, map[string]string{"db-2": ok, "db-3": page(1, "900")}, ""},
		"primary, all behind":           {"db-1", online, 2, map[string]bool{"db-2": true}, map[string]string{"db-2": page(1, "900")}, "no replica to rely on"},
		"primary, replica cut off":      {"db-1", online, 2, map[string]bool{"db-2": true}, map[string]string{"db-2": page(0, "0")}, "no replica to rely on"},
		"primary, lag is NaN":           {"db-1", online, 2, map[string]bool{"db-2": true}, map[string]string{"db-2": page(1, "NaN")}, "no replica to rely on"},
		"primary, replica says nothing": {"db-1", online, 2, map[string]bool{"db-2": true}, nil, "no replica to rely on"},
		"primary, metric missing":       {"db-1", online, 2, map[string]bool{"db-2": true}, map[string]string{"db-2": "x 1\n"}, "no replica to rely on"},
		"two copies broken":             {"db-1", online, 3, map[string]bool{"db-2": true, "db-3": false}, map[string]string{"db-2": ok}, "database db has only 1 of 2"},
		"a copy is missing":             {"db-2", online, 3, map[string]bool{"db-1": true}, nil, "database db has only 1 of 2"},
		"only the pooler is ready":      {"db-1", online, 2, map[string]bool{"db-2": false}, nil, "database db has only 0 of 1"},
		"replica":                       {"db-2", online, 3, map[string]bool{"db-1": true, "db-3": true}, map[string]string{"db-3": ok}, ""},
		"replica, other catching up":    {"db-2", online, 3, map[string]bool{"db-1": true, "db-3": true}, map[string]string{"db-3": page(1, "900")}, "no replica to rely on"},
		"replica, storage away":         {"db-2", away, 3, map[string]bool{"db-1": true, "db-3": true}, map[string]string{"db-3": ok}, waitForStorage},
		"single, storage back":          {"db-1", online, 1, nil, nil, ""},
		"single, storage away":          {"db-1", away, 1, nil, nil, waitForStorage},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.status, w.instances, w.repl = c.storage, c.instances, c.repl
			labels := map[string]string{cnpgCluster: "db", cnpgPodRole: "instance"}
			w.pods = append(w.pods, testPod(c.dead, testNode, "data", labels, true),
				testPod("pool", "node2", "none", map[string]string{cnpgCluster: "db", cnpgPodRole: "pooler"}, true))
			for n, ready := range c.ready {
				w.pods = append(w.pods, testPod(n, "node2", "data-"+n, labels, ready))
			}
			w.loseDevice()
			w.round(0)
			if c.want == "" {
				w.round(time.Minute, c.dead)
				return
			}
			w.round(time.Minute)
			if !strings.HasPrefix(w.verdict(), c.want) {
				t.Fatalf("verdict %q, want %q", w.verdict(), c.want)
			}
		})
	}
}
