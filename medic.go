package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	ignoreAnnotation = "volume-medic/ignore" // "true" on a pod: never touch its volume
	cnpgCluster      = "cnpg.io/cluster"     // label of a CloudNativePG instance
	leaseName        = "volume-medic"
)

type config struct {
	node, namespace                string
	mountinfo, sysDir, pluginDir   string
	driver, storageAPI             string
	act                            bool
	reportOnly                     []string // namespaces that are only reported
	deadFor, turn, retryAfter      time.Duration
	maxDead, maxAttempts, interval int
}

type volumeState struct {
	since    time.Time
	last     time.Time
	attempts int
	verdict  string
}

type medic struct {
	cfg   config
	kube  *kube
	http  *http.Client
	now   func() time.Time
	dead  map[string]*volumeState // by volume hash
	stats *stats
}

// storageOnline asks the Mayastor API whether the volume can be used again.
func (m *medic) storageOnline(ctx context.Context, handle string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(m.cfg.storageAPI, "/")+"/v0/volumes/"+url.PathEscape(handle), nil)
	if err != nil {
		return false, err
	}
	resp, err := m.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("storage API: %s", resp.Status)
	}
	var v struct {
		State struct {
			Status string `json:"status"`
		} `json:"state"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v); err != nil {
		return false, err
	}
	return v.State.Status == "Online" || v.State.Status == "Degraded", nil // Degraded: usable, a copy is missing
}

// check does one round: find the volumes of this node whose device is gone and heal at most one of them.
func (m *medic) check(ctx context.Context) error {
	mounts, err := scanMounts(m.cfg.mountinfo, m.cfg.sysDir, m.cfg.pluginDir)
	if err != nil {
		return err
	}
	now := m.now()
	var dead []string
	for _, s := range mounts {
		if s.Dead {
			dead = append(dead, s.Hash)
			if m.dead[s.Hash] == nil {
				m.dead[s.Hash] = &volumeState{since: now}
				slog.Warn("block device of a mounted volume is gone", "volume_hash", s.Hash[:12], "dev", s.Dev)
			}
		}
	}
	for h, st := range m.dead {
		if !slices.Contains(dead, h) {
			slog.Info("dead mount is gone", "volume_hash", h[:12], "attempts", st.attempts, "lasted", now.Sub(st.since).Round(time.Second))
			delete(m.dead, h)
		}
	}
	defer func() { m.stats.set(len(mounts), m.dead) }()
	if len(dead) == 0 {
		return nil // the usual round: no API call at all
	}
	pvs, err := m.kube.volumes(ctx)
	if err != nil {
		return err
	}
	byHash := make(map[string]persistentVolume, len(pvs))
	for _, pv := range pvs {
		if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == m.cfg.driver {
			byHash[volumeHash(pv.Spec.CSI.Handle)] = pv
		}
	}
	for _, h := range dead {
		st := m.dead[h]
		pv, ok := byHash[h]
		if !ok || pv.Spec.Claim == nil {
			m.verdict(st, "unknown volume", "volume_hash", h[:12])
			continue
		}
		acted, err := m.heal(ctx, st, pv, len(dead))
		if err != nil {
			slog.Error("healing failed", "pv", pv.Meta.Name, "err", err)
			st.verdict = "error"
		}
		if acted {
			break
		}
	}
	return nil
}

// verdict logs a decision when it changes, not on every round.
func (m *medic) verdict(st *volumeState, v string, args ...any) {
	if st.verdict != v {
		st.verdict = v
		slog.Warn("dead volume: "+v, args...)
	}
}

func (m *medic) heal(ctx context.Context, st *volumeState, pv persistentVolume, deadHere int) (bool, error) {
	ns, claim := pv.Spec.Claim.Namespace, pv.Spec.Claim.Name
	now := m.now()
	log := []any{"claim", ns + "/" + claim, "pv", pv.Meta.Name}
	say := func(v string) (bool, error) { m.verdict(st, v, log...); return false, nil }

	switch {
	case now.Sub(st.since) < m.cfg.deadFor:
		return say("waiting to be sure")
	case deadHere > m.cfg.maxDead:
		return say("too many dead volumes on this node, reporting only")
	case st.attempts >= m.cfg.maxAttempts:
		return say("gave up, needs a person")
	case st.attempts > 0 && now.Sub(st.last) < m.cfg.retryAfter:
		return false, nil
	}
	all, err := m.kube.pods(ctx, ns, "spec.nodeName="+m.cfg.node, "")
	if err != nil {
		return false, err
	}
	// every pod on this node that uses the volume has to go, else the kubelet keeps the dead mount for the next one
	var users []pod
	for _, p := range all {
		if !p.uses(claim) || p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
			continue
		}
		if p.Meta.Annotations[ignoreAnnotation] == "true" {
			return say("ignored by annotation of " + p.Meta.Name)
		}
		if !p.controlled() {
			return say("pod " + p.Meta.Name + " has no controller, nobody would create it again")
		}
		if p.Meta.Deletion != nil {
			return say("pod " + p.Meta.Name + " is being deleted already")
		}
		users = append(users, p)
	}
	if len(users) == 0 {
		return say("no pod uses it")
	}
	online, err := m.storageOnline(ctx, pv.Spec.CSI.Handle)
	if err != nil {
		slog.Warn("volume state unknown", append(log, "err", err)...)
	}
	if !online {
		// A database with another ready instance need not wait: without the broken pod the operator can fail over.
		ok, err := m.hasReadyPeer(ctx, users)
		if err != nil {
			return false, err
		}
		if !ok {
			return say("waiting for the storage")
		}
	}
	names := make([]string, len(users))
	for i, p := range users {
		names[i] = p.Meta.Name
	}
	log = append(log, "pods", strings.Join(names, ","), "storage_online", online, "dead_for", now.Sub(st.since).Round(time.Second))
	if !m.cfg.act || slices.Contains(m.cfg.reportOnly, ns) {
		return say("would recreate the pods (report only)")
	}
	turn, err := m.kube.takeTurn(ctx, m.cfg.namespace, leaseName, m.cfg.node, now, m.cfg.turn)
	if err != nil {
		return false, err
	}
	if !turn {
		return say("waiting for its turn")
	}
	st.last = now
	st.attempts++
	m.verdict(st, fmt.Sprintf("recreating the pods, attempt %d", st.attempts), log...)
	for _, p := range users {
		if err := m.kube.deletePod(ctx, p); err != nil && !isCode(err, http.StatusNotFound) {
			return true, fmt.Errorf("delete pod %s: %w", p.Meta.Name, err)
		}
		m.stats.healed.Add(1)
	}
	return true, nil
}

// hasReadyPeer: the only user is a CloudNativePG instance and another instance of its cluster is ready.
func (m *medic) hasReadyPeer(ctx context.Context, users []pod) (bool, error) {
	if len(users) != 1 || users[0].Meta.Labels[cnpgCluster] == "" {
		return false, nil
	}
	peers, err := m.kube.pods(ctx, users[0].Meta.Namespace, "", cnpgCluster+"="+users[0].Meta.Labels[cnpgCluster])
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(peers, func(p pod) bool { return p.Meta.UID != users[0].Meta.UID && p.ready() }), nil
}
