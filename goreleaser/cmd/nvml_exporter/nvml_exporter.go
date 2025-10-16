package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

type CounterKey struct{ GPUUUID, XID string }

type Tags struct {
	GPUUUID string
	PCIE    string
	Serial  string
}

type entry struct {
	count uint64
	tags  Tags
}

type Store struct {
	mu sync.RWMutex
	m  map[CounterKey]*entry
}

func NewStore() *Store { return &Store{m: make(map[CounterKey]*entry)} }

func (s *Store) Inc(k CounterKey, t Tags) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.m[k]; ok {
		e.count++
	} else {
		s.m[k] = &entry{count: 1, tags: t}
	}
}

func (s *Store) GetSnapshot() []struct {
	Key   CounterKey
	Count uint64
	Tags  Tags
} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]struct {
		Key   CounterKey
		Count uint64
		Tags  Tags
	}, 0, len(s.m))
	for k, e := range s.m {
		out = append(out, struct {
			Key   CounterKey
			Count uint64
			Tags  Tags
		}{k, e.count, e.tags})
	}
	// Stable order for deterministic output/files
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key.GPUUUID == out[j].Key.GPUUUID {
			return out[i].Key.XID < out[j].Key.XID
		}
		return out[i].Key.GPUUUID < out[j].Key.GPUUUID
	})
	return out
}

func (s *Store) Preseed(devs []nvml.Device, baseline []string) {
	for _, d := range devs {
		t := gatherIDs(d)
		for _, xid := range baseline {
			k := CounterKey{GPUUUID: t.GPUUUID, XID: xid}
			s.mu.Lock()
			if _, ok := s.m[k]; !ok {
				s.m[k] = &entry{count: 0, tags: t}
			}
			s.mu.Unlock()
		}
	}
}

// Persist as: UUID|XID|COUNT|SERIAL (one per line)
func (s *Store) SaveAtomic(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".xid_counters_*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()

	w := bufio.NewWriter(tmp)
	for _, row := range s.GetSnapshot() {
		line := row.Key.GPUUUID + "|" + row.Key.XID + "|" + strconv.FormatUint(row.Count, 10) +
			"|" + row.Tags.Serial + "\n"
		if _, err := w.WriteString(line); err != nil {
			tmp.Close()
			_ = os.Remove(tmpPath)
			return err
		}
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	// Ensure durability
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	// Fsync directory for rename durability (best-effort on non-Unix)
	if f, err := os.Open(dir); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
	return os.Rename(tmpPath, path)
}

func (s *Store) Load(path string, allowed map[string]Tags) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Split(sc.Text(), "|")
		if len(parts) < 3 {
			continue
		}
		uuid := parts[0]
		if _, ok := allowed[uuid]; !ok {
			continue
		}
		xid := parts[1]
		n, err := strconv.ParseUint(parts[2], 10, 64)
		if err != nil {
			continue
		}
		t := allowed[uuid]
		// optionally use stored SERIAL if present:
		if len(parts) >= 4 && parts[3] != "" {
			t.Serial = parts[3]
		}
		k := CounterKey{GPUUUID: uuid, XID: xid}
		s.mu.Lock()
		s.m[k] = &entry{count: n, tags: t}
		s.mu.Unlock()
	}
	return sc.Err()
}

/*** NVML / exporter ***/

type Exporter struct {
	store        *Store
	statePath    string
	out          io.Writer
	log          *log.Logger
	replacer     *strings.Replacer
	snapshotReqC chan struct{}
}

func NewExporter(store *Store, out io.Writer, statePath string) *Exporter {
	r := strings.NewReplacer(`\`, `\\`, ",", `\,`, " ", `\ `, "=", `\=`)
	return &Exporter{
		store:        store,
		statePath:    statePath,
		out:          out,
		log:          log.New(os.Stderr, "[xid] ", log.LstdFlags),
		replacer:     r,
		snapshotReqC: make(chan struct{}, 1),
	}
}

func (e *Exporter) escTag(s string) string { return e.replacer.Replace(s) }

func (e *Exporter) printXID(k CounterKey, t Tags, n uint64) {
	fmt.Fprintf(e.out, "nvidia_xid_total,gpu_uuid=%s,xid=%s,pcie=%s,serial=%s count=%di\n",
		e.escTag(k.GPUUUID), e.escTag(k.XID), e.escTag(t.PCIE), e.escTag(t.Serial), n)
}

func (e *Exporter) printHeartbeat() {
	fmt.Fprintln(e.out, "nvidia_xid_heartbeat ping=1i")
}

func (e *Exporter) Run(ctx context.Context) error {
	if ret := nvml.Init(); ret != nvml.SUCCESS {
		return errors.New("nvml init failed: " + ret.String())
	}
	defer nvml.Shutdown()

	count, ret := nvml.DeviceGetCount()
	if ret != nvml.SUCCESS {
		return errors.New("nvml count failed: " + ret.String())
	}
	var devs []nvml.Device
	allowed := make(map[string]Tags, count)
	for i := 0; i < count; i++ {
		d, handleRet := nvml.DeviceGetHandleByIndex(i)
		if handleRet != nvml.SUCCESS {
			// handleRet.String() returns an error string with "ERROR" as a substring
			e.log.Printf("DeviceGetHandleByIndex(%d): %s", i, handleRet)
			continue
		}
		devs = append(devs, d)
		t := gatherIDs(d)
		if t.GPUUUID != "" {
			allowed[t.GPUUUID] = t
		}
	}

	// Load saved counts and preseed baselines
	if e.statePath != "" {
		if err := e.store.Load(e.statePath, allowed); err != nil {
			e.log.Printf("load: %v", err)
		}
	}
	e.store.Preseed(devs, getBaselineXIDs())

	set, r := nvml.EventSetCreate()
	if r != nvml.SUCCESS {
		return errors.New("EventSetCreate: " + r.String())
	}
	for _, d := range devs {
		if rr := nvml.DeviceRegisterEvents(d, nvml.EventTypeXidCriticalError, set); rr != nvml.SUCCESS {
			e.log.Printf("register events for %s: %s", gatherIDs(d).GPUUUID, rr)
		}
	}

	// stdin scanner → snapshot requests
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) != "" {
				continue
			}
			select {
			case e.snapshotReqC <- struct{}{}:
			default:
			}
		}
	}()

	// writer goroutine: telegraf execd
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-e.snapshotReqC:
				for _, row := range e.store.GetSnapshot() {
					e.printXID(row.Key, row.Tags, row.Count)
				}
			case <-ticker.C:
				// Heartbeat prevents execd from removing "dead" metric outputs
				// if no signal is enabled
				e.printHeartbeat()
			}
		}
	}()

	// NVML event loop
	for {
		select {
		case <-ctx.Done():
			<-writerDone
			if e.statePath != "" {
				if err := e.store.SaveAtomic(e.statePath); err != nil {
					e.log.Printf("save: %v", err)
				}
			}
			return nil
		default:
			ev, st := nvml.EventSetWait(set, 5000)
			switch st {
			case nvml.SUCCESS:
				if ev.EventType == nvml.EventTypeXidCriticalError {
					t := gatherIDs(ev.Device)
					k := CounterKey{GPUUUID: t.GPUUUID, XID: strconv.FormatUint(ev.EventData, 10)}
					e.store.Inc(k, t)
				}
			case nvml.ERROR_TIMEOUT:
				// nothing; heartbeat handled by writer ticker
			default:
				e.log.Printf("EventSetWait: %s", st)
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
}

func gatherIDs(dev nvml.Device) Tags {
	uuid, _ := dev.GetUUID()
	pci, ret := dev.GetPciInfo()
	serial, _ := dev.GetSerial()
	pcie := ""
	if ret == nvml.SUCCESS {
		pcie = string(pci.BusId[:])
		if idx := strings.IndexByte(pcie, 0); idx >= 0 {
			pcie = pcie[:idx]
		}
	}
	return Tags{GPUUUID: uuid, PCIE: pcie, Serial: serial}
}

func getBaselineXIDs() []string {
	s := strings.TrimSpace(os.Getenv("XID_BASELINE"))
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func main() {
	statePath := os.Getenv("STATE_PATH")
	if statePath == "" {
		statePath = "/var/lib/lambda/guest-agent/xid_counters.txt"
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	exp := NewExporter(NewStore(), os.Stdout, statePath)
	if err := exp.Run(ctx); err != nil {
		log.Printf("fatal: %v (GOOS=%s GOARCH=%s)", err, runtime.GOOS, runtime.GOARCH)
		os.Exit(1)
	}
}
