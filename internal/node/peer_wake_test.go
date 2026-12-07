package node

import (
	"context"
	"testing"
	"time"

	"messh/internal/wol"
)

// Upkeep must never reach an asleep peer: with wake-on-pattern NICs a ping or
// a tool listing could wake it or keep it awake.
func TestAsleepPeerIsNeverPingedOrListed(t *testing.T) {
	desktop, raspi := wakePair(t, desktopNICs)
	counts := countRequests(desktop)
	newClock(raspi, toolsMaxAge+time.Hour) // both a full list and a ping are now due
	putToSleep(t, desktop, raspi)

	raspi.probePeer(desktop.ID())
	raspi.probeIfOwed(desktop.ID())
	raspi.onSighting(announcement(desktop, true))
	time.Sleep(200 * time.Millisecond)
	if counts.pings.Load()+counts.lists.Load() != 0 || inspectMaint(raspi, desktop.ID()).running {
		t.Fatalf("an asleep peer was sent %d pings and %d tool listings", counts.pings.Load(), counts.lists.Load())
	}

	// Its awake announcement resumes upkeep: the overdue list is fetched.
	raspi.onSighting(announcement(desktop, false))
	waitFor(t, "the overdue tool list to be fetched", func() bool { return counts.lists.Load() == 1 })
	waitIdle(t, raspi, desktop.ID())
}

// A tool change is not announced to a peer known to be asleep.
func TestToolAnnouncementSkipsAsleepPeer(t *testing.T) {
	desktop, raspi := wakePair(t, desktopNICs)
	dp := &dynamicProvider{}
	raspi.register(dp)
	dp.add("voice__speak")
	waitFor(t, "the awake desktop to see the new tool", func() bool { return hasTool(desktop, "raspi", "voice__speak") })
	waitIdle(t, desktop, raspi.ID())

	putToSleep(t, desktop, raspi) // the raspi now knows the desktop is asleep
	dp.add("voice__listen")
	time.Sleep(300 * time.Millisecond)
	if hasTool(desktop, "raspi", "voice__listen") {
		t.Fatal("a change was announced to a peer that said it is going to sleep")
	}
}

// Resuming from sleep re-verifies every peer at once, even ones heard from
// moments ago, because the peers' view of this device is stale.
func TestResumeAlwaysPingsPeers(t *testing.T) {
	desktop, raspi := wakePair(t, desktopNICs)
	counts := countRequests(desktop)
	if raspi.peers.owes(desktop.ID()) != 0 {
		t.Fatal("setup: the peer was owed upkeep")
	}
	raspi.onPowerEvent(wol.Resumed)
	waitFor(t, "the resume probe", func() bool { return counts.pings.Load() == 1 })
	waitIdle(t, raspi, desktop.ID())
	if counts.lists.Load() != 0 {
		t.Fatalf("resume fetched %d tool lists; a ping is enough", counts.lists.Load())
	}
}

// A full refresh that finds the same tools notifies nobody, and the wake-info
// fetch used to hang off that notification: it must still be renewed when its
// copy is old, by explicit and background refreshes alike.
func TestWakeInfoIsRenewedByRefreshWithUnchangedTools(t *testing.T) {
	desktop, raspi := wakePair(t, desktopNICs)
	var changes int
	raspi.roster.OnChange(func() { changes++ })

	age := func() {
		t.Helper()
		old := time.Now().Add(-wakeInfoMaxAge - time.Minute)
		if err := raspi.roster.SetWake(desktop.ID(), desktopNICs, old); err != nil {
			t.Fatal(err)
		}
		raspi.wakes.mu.Lock()
		clear(raspi.wakes.fetchTry)
		raspi.wakes.mu.Unlock()
	}
	renewed := func() bool {
		p, _ := raspi.roster.Get(desktop.ID())
		return time.Since(p.WakeFetched) < time.Minute
	}

	age()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := raspi.peers.refresh(ctx, desktop.ID()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "wake info renewed by an explicit refresh", renewed)
	settleWake(t, desktop, raspi)

	age()
	newClock(raspi, toolsMaxAge+time.Second)
	raspi.probeIfOwed(desktop.ID())
	waitFor(t, "wake info renewed by a background refresh", renewed)
	settleWake(t, desktop, raspi)
	if changes != 0 {
		t.Fatalf("unchanged tools notified roster listeners %d times; the test no longer isolates the fetch", changes)
	}
}
