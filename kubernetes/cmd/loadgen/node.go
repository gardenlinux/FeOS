// SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// nodeRow is one sample of a FeOS node's host, read from /proc and /sys
// of a pod with the host's PID and network namespaces.
type nodeRow struct {
	T int64 `json:"t"`
	// CPUBusy and CPUAll are the host's jiffies since boot, busy and all.
	CPUBusy  uint64  `json:"cpuBusy"`
	CPUAll   uint64  `json:"cpuAll"`
	CPUs     int     `json:"cpus"`
	Load1    float64 `json:"load1"`
	Runnable int     `json:"runnable"`
	Threads  int     `json:"threads"`
	// Mem is /proc/meminfo in kB, the fields kept.
	Mem map[string]uint64 `json:"mem"`
	// PSI is /proc/pressure: "cpu.some" and so on, avg10 and total (µs).
	PSI map[string][2]float64 `json:"psi"`
	// Devices and tables: the pods' TAP devices, ublk disks, conntrack entries.
	Taps      int `json:"taps"`
	Ublk      int `json:"ublk"`
	Conntrack int `json:"conntrack"`
	// Procs are the processes by name: count, CPU seconds, RSS bytes,
	// threads and open files.
	Procs map[string]*procSum `json:"procs"`
}

type procSum struct {
	N       int     `json:"n"`
	CPU     float64 `json:"cpu"`
	RSS     float64 `json:"rss"`
	Threads int     `json:"threads"`
	FDs     int     `json:"fds,omitempty"`
}

// counted are the processes summed by name; those in fds also count
// their open files.
var (
	counted = map[string]bool{"feosd": true, "diskd": true, "firecracker": true, "feos-authn": true, "jailer": true}
	fds     = map[string]bool{"feosd": true, "diskd": true}
	memKept = []string{"MemTotal", "MemFree", "MemAvailable", "Cached", "AnonPages", "Shmem", "Slab", "Committed_AS", "Dirty"}
)

// nodeStats writes a sample of the host every -interval to stdout until
// it is killed.
func nodeStats(args []string) error {
	fs := flag.NewFlagSet("loadgen node", flag.ContinueOnError)
	interval := fs.Duration("interval", time.Second, "the time between samples")
	if err := fs.Parse(args); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	tk := time.NewTicker(*interval)
	defer tk.Stop()
	for {
		r := nodeRow{T: now(), Mem: map[string]uint64{}, PSI: map[string][2]float64{}, Procs: map[string]*procSum{}}
		r.CPUBusy, r.CPUAll = machineCPU()
		r.CPUs = cpus()
		r.Load1, r.Runnable, r.Threads = loadavg()
		readMem(r.Mem)
		for _, res := range []string{"cpu", "memory", "io"} {
			readPSI(res, r.PSI)
		}
		r.Taps = countGlob("/sys/class/net/pod-*")
		r.Ublk = countGlob("/sys/block/ublkb*")
		if b, err := os.ReadFile("/proc/sys/net/netfilter/nf_conntrack_count"); err == nil {
			r.Conntrack, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		readProcs(r.Procs)
		if err := enc.Encode(r); err != nil {
			return err
		}
		<-tk.C
	}
}

func cpus() int {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "cpu") && len(l) > 3 && l[3] >= '0' && l[3] <= '9' {
			n++
		}
	}
	return n
}

func loadavg() (float64, int, int) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, 0, 0
	}
	f := strings.Fields(string(b))
	if len(f) < 4 {
		return 0, 0, 0
	}
	l, _ := strconv.ParseFloat(f[0], 64)
	run, all, _ := strings.Cut(f[3], "/")
	r, _ := strconv.Atoi(run)
	a, _ := strconv.Atoi(all)
	return l, r, a
}

func readMem(m map[string]uint64) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		for _, want := range memKept {
			if k == want {
				f := strings.Fields(v)
				if len(f) > 0 {
					m[k], _ = strconv.ParseUint(f[0], 10, 64)
				}
			}
		}
	}
}

// readPSI reads /proc/pressure/<res>: some and full, avg10 and total.
func readPSI(res string, m map[string][2]float64) {
	b, err := os.ReadFile("/proc/pressure/" + res)
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 5 {
			continue
		}
		var avg10, total float64
		for _, kv := range f[1:] {
			k, v, _ := strings.Cut(kv, "=")
			switch k {
			case "avg10":
				avg10, _ = strconv.ParseFloat(v, 64)
			case "total":
				total, _ = strconv.ParseFloat(v, 64)
			}
		}
		m[res+"."+f[0]] = [2]float64{avg10, total}
	}
}

func countGlob(pattern string) int {
	m, _ := filepath.Glob(pattern)
	return len(m)
}

// readProcs sums the counted processes of the host by name.
func readProcs(out map[string]*procSum) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, e := range ents {
		pid := e.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		b, err := os.ReadFile("/proc/" + pid + "/stat")
		if err != nil {
			continue
		}
		s := string(b)
		i, j := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if i < 0 || j < i {
			continue
		}
		name := s[i+1 : j]
		if !counted[name] {
			continue
		}
		f := strings.Fields(s[j+1:])
		if len(f) < 22 {
			continue
		}
		ut, _ := strconv.ParseFloat(f[11], 64)
		st, _ := strconv.ParseFloat(f[12], 64)
		th, _ := strconv.Atoi(f[17])
		rss, _ := strconv.ParseFloat(f[21], 64)
		p := out[name]
		if p == nil {
			p = &procSum{}
			out[name] = p
		}
		p.N++
		p.CPU += (ut + st) / 100
		p.RSS += rss * 4096
		p.Threads += th
		if fds[name] {
			p.FDs += countGlob("/proc/" + pid + "/fd/*")
		}
	}
}
