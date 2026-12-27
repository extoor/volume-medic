package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	cnpgCluster  = "cnpg.io/cluster" // label of everything that belongs to a CloudNativePG cluster
	cnpgPodRole  = "cnpg.io/podRole" // "instance" for PostgreSQL itself, else a pooler or a job
	cnpgMetrics  = "9187"            // port of the metrics of an instance
	receiverUp   = "cnpg_pg_replication_is_wal_receiver_up"
	replayLag    = "cnpg_pg_replication_lag"
	metricsLimit = 4 << 20
)

type databaseCluster struct {
	Spec struct {
		Instances int `json:"instances"`
	} `json:"spec"`
	Status struct {
		Primary string `json:"currentPrimary"`
	} `json:"status"`
}

func (p pod) instance() bool { return p.Meta.Labels[cnpgPodRole] == "instance" }

func instanceMetricsURL(p pod) string {
	return "http://" + net.JoinHostPort(p.Status.IP, cnpgMetrics) + "/metrics"
}

// databaseBlocks says why the instance p must not be deleted now; "" means it may be.
//
//   - A cluster of one instance: only with its storage back, nobody else has the data in service.
//   - Every other instance has to be ready: two broken copies are a case for a person.
//   - The primary goes only if a replica has all it was sent. It need not wait for the storage: PostgreSQL stays Running on
//     a dead disk, and the operator fails over only once the pod is gone.
//   - A replica goes only if every other replica follows the primary, so copies are healed one after the other.
func (m *medic) databaseBlocks(ctx context.Context, p pod, online bool) (string, error) {
	name := p.Meta.Labels[cnpgCluster]
	db, err := m.kube.database(ctx, p.Meta.Namespace, name)
	if err != nil {
		return "", err
	}
	primary := p.Meta.Name == db.Status.Primary
	if !online && (!primary || db.Spec.Instances < 2) {
		return waitForStorage, nil
	}
	if db.Spec.Instances < 2 {
		return "", nil
	}
	peers, err := m.kube.pods(ctx, p.Meta.Namespace, "", cnpgCluster+"="+name)
	if err != nil {
		return "", err
	}
	peers = slices.DeleteFunc(peers, func(x pod) bool { return !x.instance() || x.Meta.UID == p.Meta.UID })
	if n := len(slices.DeleteFunc(slices.Clone(peers), func(x pod) bool { return !x.ready() })); n < db.Spec.Instances-1 {
		return fmt.Sprintf("database %s has only %d of %d other instances ready, needs a person", name, n, db.Spec.Instances-1), nil
	}
	followers, behind := 0, ""
	for _, x := range peers {
		if x.Meta.Name == db.Status.Primary {
			continue
		}
		if why := m.behind(ctx, x); why != "" {
			behind = x.Meta.Name + " " + why
			continue
		}
		followers++
	}
	if behind != "" && !primary || primary && followers == 0 {
		return "no replica to rely on: " + behind, nil
	}
	return "", nil
}

// behind says why a replica may lack data, "" if it has everything the primary has sent. The primary sends WAL only after it
// is on its own disk, so with a dead disk nothing newer exists than what a connected replica has got.
func (m *medic) behind(ctx context.Context, p pod) string {
	v, err := m.metrics(ctx, m.metricsURL(p), receiverUp, replayLag)
	if err != nil {
		return "does not tell its replication state: " + err.Error()
	}
	up, okUp := v[receiverUp]
	lag, okLag := v[replayLag]
	switch {
	case !okUp || !okLag:
		return "does not tell its replication state"
	case up != 1:
		return "is not connected to the primary"
	case !(lag <= m.cfg.maxLag.Seconds()): // NaN is not good enough either
		return "is behind the primary by more than " + m.cfg.maxLag.String()
	}
	return ""
}

// metrics reads single values without labels from a Prometheus page.
func (m *medic) metrics(ctx context.Context, address string, names ...string) (map[string]float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metrics: %s", resp.Status)
	}
	out := make(map[string]float64, len(names))
	lines := bufio.NewScanner(io.LimitReader(resp.Body, metricsLimit))
	lines.Buffer(nil, 1<<20)
	for len(out) < len(names) && lines.Scan() {
		f := strings.Fields(lines.Text())
		if len(f) >= 2 && slices.Contains(names, f[0]) {
			if x, err := strconv.ParseFloat(f[1], 64); err == nil {
				out[f[0]] = x
			}
		}
	}
	return out, lines.Err()
}

func (k *kube) database(ctx context.Context, ns, name string) (databaseCluster, error) {
	var c databaseCluster
	err := k.do(ctx, http.MethodGet, "/apis/postgresql.cnpg.io/v1/namespaces/"+url.PathEscape(ns)+"/clusters/"+url.PathEscape(name), nil, &c)
	return c, err
}
