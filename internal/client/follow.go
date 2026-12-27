package client

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lmorchard/wideboi/internal/protocol"
	"github.com/lmorchard/wideboi/internal/transport"
)

// statusFlashTTL is how long a follow notice stays in the status bar.
const statusFlashTTL = 6 * time.Second

// Follow mode (#329) mirrors another client's focus and scroll. The
// client keeps three pieces of state: the leader it follows (by reported
// client id), how many clients follow it, and whether the follow was
// read-only. Only a leader reports: a follower sends nothing but the
// request to start or stop, which is what keeps an unfollowed session
// free of follow traffic.
//
// Breaking is deliberate. Any manual navigation that would desync the
// mirror -- focusing another column, scrolling, clicking another pane --
// stops following and says so in the status bar, instead of being
// silently undone by the next leader report.

// Follow asks the server to mirror the client with the given id.
// protocol.FollowFirstActive asks for the first other attached client.
// readOnly suppresses this client's input while it follows.
func (c *Client) Follow(ctx context.Context, leaderID int, readOnly bool) {
	c.mu.Lock()
	c.followReadOnly = readOnly
	c.followRequested = leaderID
	c.mu.Unlock()
	c.transport.SendClient(ctx, protocol.MsgFollow{LeaderID: leaderID})
}

// Unfollow stops following, if this client was.
func (c *Client) Unfollow(ctx context.Context) {
	c.mu.Lock()
	following := c.followLeader != 0 || c.followRequested != 0
	c.followRequested = 0
	c.followLeader = 0
	c.mu.Unlock()
	if following {
		c.transport.SendClient(ctx, protocol.MsgFollow{LeaderID: 0})
	}
}

// Following reports the leader this client mirrors (0 when it follows
// nobody) and whether input is suppressed.
func (c *Client) Following() (leader int, readOnly bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.followLeader, c.followReadOnly
}

// FollowerCount reports how many clients mirror this one.
func (c *Client) FollowerCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.followers
}

// applyFollowStateLocked records the server's answer and moves focus to
// the leader's pane. A non-empty Error means the request did not start a
// follow; the previous target, if any, stays put.
func (c *Client) applyFollowStateLocked(m protocol.MsgFollowState) {
	if m.Error != "" {
		c.followRequested = 0
		c.flashLocked("follow: " + m.Error)
		return
	}
	c.followLeader = m.LeaderID
	c.followRequested = 0
	if m.LeaderID == 0 {
		c.followReadOnly = false
		c.flashLocked("follow stopped")
		return
	}
	if m.LeaderPane > 0 {
		c.followLeaderPane = m.LeaderPane
		c.focusPaneLocked(m.LeaderPane)
	}
	c.flashLocked(fmt.Sprintf("following client %d", m.LeaderID))
}

// focusPaneLocked focuses id locally without breaking follow: this is
// the mirror applying the leader's focus.
func (c *Client) focusPaneLocked(id int) {
	if _, ok := c.paneUpdates[id]; !ok {
		if c.strip == nil {
			return
		}
	}
	c.strip.FocusPaneID(id)
	c.focusPaneID = c.strip.FocusedPaneID()
	c.markSeenLocked(c.focusPaneID)
	c.updatePlacementsLocked()
}

// flashLocked posts a short-lived status-bar message. c.mu held.
func (c *Client) flashLocked(msg string) {
	if msg == "" {
		return
	}
	c.statusFlash = msg
	c.statusFlashUntil = time.Now().Add(statusFlashTTL)
}

// breakFollowLocked stops following because the user navigated. It
// reports whether it broke a follow, so callers can skip the navigation
// when the follow ignored input.
func (c *Client) breakFollowLocked(out *[]transport.ClientMessage) bool {
	if c.followLeader == 0 && c.followRequested == 0 {
		return false
	}
	c.followLeader = 0
	c.followRequested = 0
	c.followReadOnly = false
	c.flashLocked("follow stopped: you moved")
	if out != nil {
		*out = append(*out, protocol.MsgFollow{LeaderID: 0})
	}
	return true
}

// readOnlyFollowingLocked reports whether this client must not send
// input: a read-only follower observes without driving anything.
func (c *Client) readOnlyFollowingLocked() bool {
	return c.followReadOnly && (c.followLeader != 0 || c.followRequested != 0)
}

// reportFollowLocked queues a report of this leader's focus and scroll.
// Followers only, so an ordinary session sends nothing.
func (c *Client) reportFollowLocked(out *[]transport.ClientMessage) {
	if c.followers == 0 || c.followPaneID() == 0 {
		return
	}
	paneID := c.focusPaneID
	if paneID == 0 {
		return
	}
	report := protocol.MsgFollowReport{PaneID: paneID}
	if pu, ok := c.paneUpdates[paneID]; ok {
		report.ScrollOffset = pu.ScrollOffset
		report.ScrollSet = true
	}
	*out = append(*out, report)
}

// followPaneID is separated out so reportFollowLocked reads clearly.
func (c *Client) followPaneID() int { return c.focusPaneID }

// RunLocalCommand runs a command that changes this client's own state,
// which a separate command connection cannot do. It reports whether it
// handled the line; the caller falls through to the registry otherwise.
func (c *Client) RunLocalCommand(ctx context.Context, line string) (bool, error) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false, nil
	}
	switch strings.ToLower(fields[0]) {
	case "follow":
		leader := protocol.FollowFirstActive
		if len(fields) > 1 {
			id, err := strconv.Atoi(fields[1])
			if err != nil || id <= 0 {
				return true, fmt.Errorf("follow: client id must be a positive number, got %q", fields[1])
			}
			leader = id
		}
		readOnly := slices.Contains(fields[1:], "--read-only")
		c.Follow(ctx, leader, readOnly)
		return true, nil
	case "unfollow":
		c.Unfollow(ctx)
		return true, nil
	}
	return false, nil
}

// focusUserLocked focuses id from a pointer click. That is navigation,
// so it stops a follow instead of letting the next report undo it, and
// a leader reports the new focus. c.mu held.
func (c *Client) focusUserLocked(id int, out *[]transport.ClientMessage) {
	c.breakFollowLocked(out)
	c.strip.FocusPaneID(id)
	c.focusPaneID = c.strip.FocusedPaneID()
	c.markSeenLocked(c.focusPaneID)
	c.updatePlacementsLocked()
	c.reportFollowLocked(out)
}

// followTagLocked is the status-bar indicator, empty when follow mode is
// not in use on either side. c.mu held.
func (c *Client) followTagLocked() string {
	if c.followLeader != 0 {
		tag := fmt.Sprintf("→ follow #%d", c.followLeader)
		if c.followReadOnly {
			tag += " (ro)"
		}
		return tag
	}
	if c.followRequested != 0 {
		return "→ follow…"
	}
	if c.followers > 0 {
		if c.followers == 1 {
			return "1 follower"
		}
		return fmt.Sprintf("%d followers", c.followers)
	}
	return ""
}
