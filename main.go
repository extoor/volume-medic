// volume-medic recreates pods whose volume lost its block device: after an NVMe-oF target was away for longer than the
// kernel waits, the device is removed and the mount stays dead for ever, also when the storage is back. Kubernetes
// restarts the container, but only a new pod gets a new mount. One copy runs on every node and cares for that node only.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var version = "dev"

type stats struct {
	mu      sync.Mutex
	staged  int
	dead    int
	stuck   int
	last    time.Time
	healed  atomic.Int64
	failing atomic.Int64
}

func (s *stats) set(staged int, dead map[string]*volumeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.staged, s.dead, s.stuck, s.last = staged, len(dead), 0, time.Now()
	for _, d := range dead {
		if strings.HasSuffix(d.verdict, "needs a person") || strings.HasPrefix(d.verdict, "too many") {
			s.stuck++
		}
	}
}

func (s *stats) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	for _, x := range []struct {
		name, kind, help string
		v                float64
	}{
		{"staged_volumes", "gauge", "Volumes of the driver mounted on this node.", float64(s.staged)},
		{"dead_volumes", "gauge", "Mounted volumes whose block device is gone.", float64(s.dead)},
		{"stuck_volumes", "gauge", "Dead volumes that need a person.", float64(s.stuck)},
		{"pods_deleted_total", "counter", "Pods deleted so that they get a new mount.", float64(s.healed.Load())},
		{"failed_checks_total", "counter", "Rounds that ended with an error.", float64(s.failing.Load())},
		{"last_check_timestamp_seconds", "gauge", "End of the last good round.", float64(s.last.Unix())},
	} {
		fmt.Fprintf(w, "# HELP volume_medic_%s %s\n# TYPE volume_medic_%[1]s %[3]s\nvolume_medic_%[1]s %[4]g\n", x.name, x.help, x.kind, x.v)
	}
}

func (s *stats) healthy(max time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.last) < max
}

func env(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

func main() {
	var c config
	var interval time.Duration
	var only string
	const driver = "io.openebs.csi-mayastor"
	flag.StringVar(&c.node, "node", env("NODE_NAME", ""), "name of this node (NODE_NAME)")
	flag.StringVar(&c.namespace, "namespace", env("POD_NAMESPACE", ""), "namespace of the lease (POD_NAMESPACE)")
	flag.StringVar(&c.driver, "driver", driver, "CSI driver to watch")
	flag.StringVar(&c.pluginDir, "plugin-dir", "/var/lib/kubelet/plugins/kubernetes.io/csi/"+driver, "where the kubelet stages its volumes")
	flag.StringVar(&c.mountinfo, "mountinfo", "/proc/self/mountinfo", "mount table")
	flag.StringVar(&c.sysDir, "sys", "/sys", "sysfs")
	flag.StringVar(&c.storageAPI, "storage-api", "http://openebs-api-rest.openebs.svc:8081", "Mayastor REST API")
	flag.BoolVar(&c.act, "act", env("VOLUME_MEDIC_ACT", "") == "true", "delete pods; without it only report (VOLUME_MEDIC_ACT)")
	flag.StringVar(&only, "report-only", "", "namespaces that are only reported, comma separated")
	flag.DurationVar(&interval, "interval", 30*time.Second, "time between two rounds")
	flag.DurationVar(&c.deadFor, "dead-for", time.Minute, "a device has to be gone this long")
	flag.DurationVar(&c.turn, "turn", time.Minute, "pause between two actions in the whole cluster")
	flag.DurationVar(&c.retryAfter, "retry-after", 10*time.Minute, "pause before the same volume is tried again")
	flag.DurationVar(&c.maxLag, "max-lag", 30*time.Second, "replication lag up to which a database replica counts as following")
	flag.IntVar(&c.maxAttempts, "max-attempts", 3, "tries per dead volume, then a person has to look")
	flag.IntVar(&c.maxDead, "max-dead", 6, "with more dead volumes on this node only report")
	listen := flag.String("listen", ":9809", "address of /metrics and /healthz")
	level := flag.String("log-level", env("VOLUME_MEDIC_LOG_LEVEL", "info"), "debug, info, warn, error (VOLUME_MEDIC_LOG_LEVEL)")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println("volume-medic", version)
		return
	}
	var lv slog.Level
	if err := lv.UnmarshalText([]byte(*level)); err != nil {
		fmt.Fprintln(os.Stderr, "bad --log-level:", err)
		os.Exit(2)
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lv})))
	c.reportOnly = strings.FieldsFunc(only, func(r rune) bool { return r == ',' || r == ' ' })
	if err := run(c, interval, *listen); err != nil {
		slog.Error("stopped", "err", err)
		os.Exit(1)
	}
}

func run(c config, interval time.Duration, listen string) error {
	if c.node == "" || c.namespace == "" || interval <= 0 {
		return errors.New("--node, --namespace and a positive --interval are needed")
	}
	k, err := newKube()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	m := &medic{cfg: c, kube: k, http: &http.Client{Timeout: 10 * time.Second}, metricsURL: instanceMetricsURL, now: time.Now, dead: map[string]*volumeState{}, stats: &stats{last: time.Now()}, closed: c.act}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.stats)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !m.stats.healthy(10 * interval) {
			http.Error(w, "no good round lately", http.StatusServiceUnavailable)
		}
	})
	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	defer srv.Close()
	slog.Info("started", "version", version, "node", c.node, "driver", c.driver, "act", c.act, "report_only", c.reportOnly, "interval", interval)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		round, cancel := context.WithTimeout(ctx, time.Minute)
		if err := m.check(round); err != nil && ctx.Err() == nil {
			m.stats.failing.Add(1)
			slog.Error("round failed", "err", err)
		}
		cancel()
		if m.closed {
			t.Reset(min(interval, closedPace))
		} else {
			t.Reset(interval)
		}
		select {
		case <-ctx.Done():
			slog.Info("stopping")
			end, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			return m.reopen(end, true)
		case err := <-failed:
			return err
		case <-t.C:
		}
	}
}
