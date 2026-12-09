// verify.go — the final check: every live member read end to end and
// reconciled against the publish log.
package main

import (
	"context"
	"fmt"
	"os"
	"time"
)

func (demo *Demo) verify() {
	ctx := context.Background()
	published := demo.published.Load()

	live := func() []*Member {
		var out []*Member
		for _, member := range demo.members {
			if eng, _ := member.snapshot(); eng != nil {
				out = append(out, member)
			}
		}

		return out
	}()

	// Wait for the live members to agree with each other.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		heads := map[int64]bool{}
		for _, member := range live {
			eng, _ := member.snapshot()
			h, _ := eng.Head(ctx, ns)
			heads[h] = true
		}

		if len(heads) == 1 {
			break
		}

		time.Sleep(100 * time.Millisecond)
	}

	fmt.Printf("\n%s writer got %d rows acknowledged\n", cyan("publish log:"), published)

	var refHead int64 = -1
	ok := true
	for _, member := range demo.members {
		eng, _ := member.snapshot()
		if eng == nil {
			fmt.Printf("  %-4s DEAD\n", member.name)
			continue
		}

		head, _ := eng.Head(ctx, ns)
		rr, err := eng.Read(ctx, ns, 0, head)
		ordered := err == nil && int64(len(rr.Records)) == head
		if ordered {
			last := int64(-1)
			for k := range rr.Records {
				v, isInt := rr.Records[k]["i"].(int64)
				if !isInt || v <= last {
					ordered = false
					break
				}

				last = v
			}
		}

		if refHead == -1 {
			refHead = head
		}

		verdict := green("OK")
		if !ordered || head != refHead {
			verdict = red("MISMATCH")
			ok = false
		}

		fmt.Printf("  %-4s LIVE  head %7d  rows %7d  ordered %v  %s\n", member.name, head, len(rr.Records), ordered, verdict)
	}

	switch {
	case !ok:
		fmt.Println(red("VERIFY FAILED: live members disagree"))
		os.Exit(1)
	case refHead > published:
		fmt.Println(red(fmt.Sprintf("VERIFY FAILED: members hold %d rows but only %d were acknowledged — rows appeared from nowhere.", refHead, published)))
		os.Exit(1)
	case refHead == published:
		fmt.Println(green(fmt.Sprintf("VERIFIED: all live members identical at %d — every acknowledged row present, exactly once.", refHead)))
	default:
		fmt.Println(green(fmt.Sprintf("VERIFIED: all live members identical at %demo.", refHead)))
		fmt.Printf("%s %d acknowledged vs %d converged — %d rows died with the killed primary before they shipped (failover contract: a client that does not replay loses them).\n",
			yellow("delta:"), published, refHead, published-refHead)
	}
}

// ---------- dashboard ----------
