// dashboard.go — everything about SHOWING the demo: the ANSI frame loop,
// the events feed, keyboard controls, and terminal color helpers. Nothing
// in here changes cluster state except the keys that call the levers.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/quantumwake/statefs/node"
)

func (demo *Demo) render(ctx context.Context, done chan<- struct{}) {
	defer close(done)

	if !*plain {
		fmt.Print("\033[?25l")
		defer fmt.Print("\033[?25h")
	}

	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	start := time.Now()

	for {
		select {
		case <-ctx.Done():
			demo.frame(start)
			return
		case <-t.C:
			demo.frame(start)
		}
	}
}

func (demo *Demo) frame(start time.Time) {
	var b strings.Builder
	ctx := context.Background()

	v, _ := demo.cli.Group(ctx, demo.group)
	note, _ := demo.actNote.Load().(string)
	fmt.Fprintf(&b, "%s | term %d | acked %d | t+%4.1fs | %s\n",
		cyan("statefs cluster - members are node.Node"), v.Term, demo.published.Load(), time.Since(start).Seconds(), note)
	fmt.Fprintln(&b, dim(strings.Repeat("=", 96)))

	for i, member := range demo.members {
		memberEngine, memberNode := member.snapshot()
		if memberNode == nil {
			fmt.Fprintf(&b, "%d  %-4s %s\n", i+1, member.name, red("DEAD (killed — press key to rejoin from scratch)"))
			continue
		}

		status := memberNode.Status()
		head, _ := memberEngine.Head(ctx, ns)

		dirStatus := "-"
		for _, in := range v.Instances {
			if in.ID == member.id {
				dirStatus = string(in.Status)
			}
		}

		hue := green
		if status.Role == node.RolePrimary {
			hue = cyan
		}

		fmt.Fprintf(&b, "%d  %-4s %s door %s  head %8d  lease %5.1fs  dir:%s\n",
			i+1, member.name, hue(fmt.Sprintf("%-8s", status.Role)), fmt.Sprintf("%-11s", status.Door),
			head, max(0, status.LeaseRemaining.Seconds()), dim(dirStatus))
	}

	fmt.Fprintln(&b, dim(strings.Repeat("-", 96)))
	for i, e := range demo.events() {
		if i >= 4 {
			break
		}

		fmt.Fprintf(&b, "%s %s\n", dim("event:"), e)
	}

	if demo.interactive {
		fmt.Fprintln(&b, dim(fmt.Sprintf("keys: 1-%d kill/rejoin | f switchover | q quit", len(demo.members))))
	}

	if *plain {
		fmt.Print(b.String() + "\n")
		return
	}

	os.Stdout.WriteString("\033[H" + strings.ReplaceAll(b.String(), "\n", "\033[K\n") + "\033[J")
}

// events pulls the directory's recent event feed (best effort — it is a UI
// endpoint, so the demo fetches it with plain HTTP).
func (demo *Demo) events() []string {
	resp, err := http.Get(demo.base + "/events")
	if err != nil {
		return nil
	}

	defer resp.Body.Close()
	var evs []struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
	}

	_ = json.NewDecoder(resp.Body).Decode(&evs)
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Kind+" — "+e.Message)
	}

	return out
}

// ---------- keys + paint ----------

func (demo *Demo) keys(ctx context.Context, quit context.CancelFunc) {
	if !demo.interactive {
		return
	}

	buf := make([]byte, 1)
	for ctx.Err() == nil {
		n, err := os.Stdin.Read(buf)
		if err != nil || n == 0 {
			return
		}

		switch c := buf[0]; {
		case c == 'q' || c == 3:
			quit()
		case c == 'f':
			demo.actNote.Store("switchover (key)")
			demo.switchover(ctx)
		case c >= '1' && c <= '9':
			if idx := int(c - '1'); idx < len(demo.members) {
				member := demo.members[idx]
				if _, memberNode := member.snapshot(); memberNode != nil {
					demo.kill(member)
				} else {
					demo.revive(member)
				}
			}
		}
	}
}

func gameOn() (bool, func()) {
	noop := func() {}
	if *plain {
		return false, noop
	}

	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false, noop
	}

	saved, err := stty("-g")
	if err != nil {
		return false, noop
	}

	if _, err := stty("-icanon", "-echo", "min", "1", "time", "0"); err != nil {
		return false, noop
	}

	return true, func() { _, _ = stty(strings.TrimSpace(saved)) }
}

func stty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return string(out), err
}

func paint(code, s string) string {
	if *plain {
		return s
	}

	return "\033[" + code + "m" + s + "\033[0m"
}

func dim(s string) string    { return paint("2", s) }
func red(s string) string    { return paint("31;1", s) }
func green(s string) string  { return paint("32", s) }
func yellow(s string) string { return paint("33", s) }
func cyan(s string) string   { return paint("36;1", s) }
