package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	saDir       = "/var/run/secrets/kubernetes.io/serviceaccount"
	maxResponse = 32 << 20 // a list of all PersistentVolumes stays far below it
)

type meta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace,omitempty"`
	UID             string            `json:"uid,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Deletion        *time.Time        `json:"deletionTimestamp,omitempty"`
	Owners          []owner           `json:"ownerReferences,omitempty"`
}

type owner struct {
	Kind       string `json:"kind"`
	Controller bool   `json:"controller"`
}

type pod struct {
	Meta meta `json:"metadata"`
	Spec struct {
		Volumes []struct {
			PVC *struct {
				Claim string `json:"claimName"`
			} `json:"persistentVolumeClaim"`
		} `json:"volumes"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		IP         string `json:"podIP"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

func (p pod) ready() bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True" && p.Meta.Deletion == nil
		}
	}
	return false
}

func (p pod) controlled() bool {
	return slices.ContainsFunc(p.Meta.Owners, func(o owner) bool { return o.Controller })
}

// overlaps: the controller of this pod may start the next one while this one still holds the volume. A StatefulSet and
// CloudNativePG give the new pod the same name, so they have to wait.
func (p pod) overlaps() bool {
	return slices.ContainsFunc(p.Meta.Owners, func(o owner) bool { return o.Controller && o.Kind != "StatefulSet" && o.Kind != "Cluster" })
}

func (p pod) claims() []string {
	var out []string
	for _, v := range p.Spec.Volumes {
		if v.PVC != nil {
			out = append(out, v.PVC.Claim)
		}
	}
	return out
}

func (p pod) uses(claim string) bool { return slices.Contains(p.claims(), claim) }

type persistentVolume struct {
	Meta meta `json:"metadata"`
	Spec struct {
		Claim *struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"claimRef"`
		CSI *struct {
			Driver string `json:"driver"`
			Handle string `json:"volumeHandle"`
		} `json:"csi"`
	} `json:"spec"`
}

// kube is a minimal API client: a handful of calls do not need client-go.
type kube struct {
	base, tokenFile string
	http            *http.Client
}

type apiError struct {
	Code int
	Msg  string
}

func (e *apiError) Error() string { return fmt.Sprintf("kubernetes API: %d %s", e.Code, e.Msg) }

func isCode(err error, code int) bool {
	var e *apiError
	return errors.As(err, &e) && e.Code == code
}

func newKube() (*kube, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not in a cluster: KUBERNETES_SERVICE_HOST is empty")
	}
	ca, err := os.ReadFile(filepath.Join(saDir, "ca.crt"))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificate in ca.crt")
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return &kube{base: "https://" + host + ":" + port, tokenFile: filepath.Join(saDir, "token"), http: &http.Client{
		Timeout:   20 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}, IdleConnTimeout: 90 * time.Second},
	}}, nil
}

func (k *kube) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.base+path, body)
	if err != nil {
		return err
	}
	if k.tokenFile != "" {
		token, err := os.ReadFile(k.tokenFile) // read each time: the kubelet rotates it
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		kind := "application/json"
		if method == http.MethodPatch {
			kind = "application/merge-patch+json"
		}
		req.Header.Set("Content-Type", kind)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	lim := io.LimitReader(resp.Body, maxResponse)
	if resp.StatusCode >= 300 {
		var st struct {
			Message string `json:"message"`
		}
		_ = json.NewDecoder(lim).Decode(&st)
		return &apiError{resp.StatusCode, st.Message}
	}
	if out == nil {
		_, err = io.Copy(io.Discard, lim)
		return err
	}
	return json.NewDecoder(lim).Decode(out)
}

func (k *kube) volumes(ctx context.Context) ([]persistentVolume, error) {
	var l struct {
		Items []persistentVolume `json:"items"`
	}
	return l.Items, k.do(ctx, http.MethodGet, "/api/v1/persistentvolumes", nil, &l)
}

// pods lists the pods of a namespace, narrowed by field or label selector.
func (k *kube) pods(ctx context.Context, ns, field, label string) ([]pod, error) {
	q := url.Values{}
	if field != "" {
		q.Set("fieldSelector", field)
	}
	if label != "" {
		q.Set("labelSelector", label)
	}
	var l struct {
		Items []pod `json:"items"`
	}
	return l.Items, k.do(ctx, http.MethodGet, "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods?"+q.Encode(), nil, &l)
}

// deletePod deletes exactly this pod (UID precondition) with its normal grace period, never by force.
func (k *kube) deletePod(ctx context.Context, p pod) error {
	in := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": p.Meta.UID}}
	return k.do(ctx, http.MethodDelete, "/api/v1/namespaces/"+url.PathEscape(p.Meta.Namespace)+"/pods/"+url.PathEscape(p.Meta.Name), in, nil)
}

// closeNode keeps new pods off the node (or lets them in again) with a taint of its own. The API replaces the list of
// taints as a whole, so the others are read and sent back; the resourceVersion refuses the write if the node changed since.
func (k *kube) closeNode(ctx context.Context, node string, closed bool) error {
	path := "/api/v1/nodes/" + url.PathEscape(node)
	var err error
	for range 3 { // the kubelet and others write to a node all the time
		var n struct {
			Meta meta `json:"metadata"`
			Spec struct {
				Taints []map[string]any `json:"taints"`
			} `json:"spec"`
		}
		if err = k.do(ctx, http.MethodGet, path, nil, &n); err != nil {
			return err
		}
		others := slices.DeleteFunc(slices.Clone(n.Spec.Taints), func(t map[string]any) bool { return t["key"] == taintKey })
		if (len(others) < len(n.Spec.Taints)) == closed {
			return nil // as wanted already
		}
		if closed {
			others = append(others, map[string]any{"key": taintKey, "effect": "NoSchedule"})
		}
		in := map[string]any{"metadata": map[string]any{"resourceVersion": n.Meta.ResourceVersion}, "spec": map[string]any{"taints": others}}
		if err = k.do(ctx, http.MethodPatch, path, in, nil); !isCode(err, http.StatusConflict) {
			return err
		}
	}
	return err
}

type lease struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Meta       meta   `json:"metadata"`
	Spec       struct {
		Holder   string `json:"holderIdentity,omitempty"`
		Duration int    `json:"leaseDurationSeconds,omitempty"`
		Renewed  string `json:"renewTime,omitempty"`
	} `json:"spec"`
}

const microTime = "2006-01-02T15:04:05.000000Z07:00"

// takeTurn claims the cluster-wide turn for d: only one volume in the whole cluster is healed per turn. The lease is
// never released early, so it is the pause between two actions as well.
func (k *kube) takeTurn(ctx context.Context, ns, name, holder string, now time.Time, d time.Duration) (bool, error) {
	list := "/apis/coordination.k8s.io/v1/namespaces/" + url.PathEscape(ns) + "/leases"
	method, path := http.MethodPut, list+"/"+url.PathEscape(name)
	var l lease
	// The service creates the lease itself: Argo CD leaves Leases of a chart out without a word.
	if err := k.do(ctx, http.MethodGet, path, nil, &l); isCode(err, http.StatusNotFound) {
		method, path, l.Meta.Name = http.MethodPost, list, name
	} else if err != nil {
		return false, err
	}
	if t, err := time.Parse(time.RFC3339Nano, l.Spec.Renewed); err == nil && now.Before(t.Add(time.Duration(l.Spec.Duration)*time.Second)) {
		return false, nil
	}
	l.APIVersion, l.Kind = "coordination.k8s.io/v1", "Lease"
	l.Spec.Holder, l.Spec.Duration, l.Spec.Renewed = holder, int(d.Seconds()), now.UTC().Format(microTime)
	err := k.do(ctx, method, path, l, nil) // a lost race is a 409: by resourceVersion, or because it exists by now
	if isCode(err, http.StatusConflict) {
		return false, nil
	}
	return err == nil, err
}
