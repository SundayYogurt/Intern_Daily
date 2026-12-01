package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
)

// Consent-based screen viewing of the app itself (not the user's desktop).
// An admin requests a session; the user must accept it in the app; while active the
// user's client uploads a sanitized snapshot of the page (password fields masked)
// and the admin polls for it. Either side can stop. Start/end are logged in the
// user's chat so they always have a record. Sessions live in memory (single instance).

const (
	cobrowsePendingTTL = 2 * time.Minute
	cobrowseIdleTTL    = 30 * time.Second
	cobrowseMaxLength  = 30 * time.Minute
	cobrowseMaxHTML    = 3 << 20
)

type cobrowseSession struct {
	ID        string
	AdminID   int64
	AdminName string
	UserID    int64
	Status    string // pending, active, declined, ended
	EndReason string
	Created   time.Time
	Started   time.Time
	LastFrame time.Time
	Head      string
	HTML      string
	HTMLSeq   int
	State     json.RawMessage
	StateSeq  int
}

var cobrowse = struct {
	sync.Mutex
	m map[string]*cobrowseSession
}{m: map[string]*cobrowseSession{}}

func newSessionID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// expireLocked updates timed-out sessions; caller holds the lock. Returns sessions that just ended.
func expireLocked(now time.Time) []*cobrowseSession {
	var ended []*cobrowseSession
	for id, s := range cobrowse.m {
		switch {
		case s.Status == "pending" && now.Sub(s.Created) > cobrowsePendingTTL:
			s.Status, s.EndReason = "declined", "timeout"
		case s.Status == "active" && (now.Sub(s.LastFrame) > cobrowseIdleTTL || now.Sub(s.Started) > cobrowseMaxLength):
			s.Status, s.EndReason = "ended", "timeout"
			s.Head, s.HTML = "", ""
			ended = append(ended, s)
		case (s.Status == "declined" || s.Status == "ended") && now.Sub(s.Created) > cobrowseMaxLength+time.Hour:
			delete(cobrowse.m, id)
		}
	}
	return ended
}

func logCobrowseEnd(s *cobrowseSession) {
	insertMessage(s.UserID, s.AdminID, true, "system", "สิ้นสุดการดูหน้าจอโดย "+s.AdminName)
}

func withCobrowse(fn func(now time.Time)) {
	now := time.Now()
	cobrowse.Lock()
	ended := expireLocked(now)
	fn(now)
	cobrowse.Unlock()
	for _, s := range ended {
		logCobrowseEnd(s)
	}
}

// cobrowseForUser returns the pending request or active session the user must see.
func cobrowseForUser(userID int64) fiber.Map {
	var out fiber.Map
	withCobrowse(func(time.Time) {
		for _, s := range cobrowse.m {
			if s.UserID == userID && (s.Status == "pending" || s.Status == "active") {
				out = fiber.Map{"id": s.ID, "status": s.Status, "admin_name": s.AdminName}
				return
			}
		}
	})
	return out
}

func cobrowseForAdmin(userID int64) fiber.Map { return cobrowseForUser(userID) }

// POST /api/admin/cobrowse {user_id}
func adminStartCobrowse(c *fiber.Ctx) error {
	admin, ok := requireAdmin(c)
	if !ok {
		return nil
	}
	var in struct {
		UserID int64 `json:"user_id"`
	}
	if c.BodyParser(&in) != nil || in.UserID == 0 {
		return fail(c, 400, "ข้อมูลไม่ถูกต้อง")
	}
	if in.UserID == admin.ID {
		return fail(c, 400, "ดูหน้าจอตัวเองไม่ได้")
	}
	var exists bool
	if db.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE id=?)`, in.UserID).Scan(&exists) != nil || !exists {
		return fail(c, 404, "ไม่พบผู้ใช้")
	}
	var session *cobrowseSession
	withCobrowse(func(now time.Time) {
		for _, s := range cobrowse.m {
			if s.UserID == in.UserID && (s.Status == "pending" || s.Status == "active") {
				session = s
				return
			}
		}
		session = &cobrowseSession{ID: newSessionID(), AdminID: admin.ID, AdminName: admin.Name, UserID: in.UserID, Status: "pending", Created: now}
		cobrowse.m[session.ID] = session
	})
	if session.AdminID != admin.ID {
		return fail(c, 409, "ผู้ดูแลคนอื่นกำลังขอ/ดูหน้าจอผู้ใช้นี้อยู่")
	}
	return c.JSON(fiber.Map{"id": session.ID, "status": session.Status})
}

// GET /api/admin/cobrowse/:sid?since=N
func adminPollCobrowse(c *fiber.Ctx) error {
	admin, ok := requireAdmin(c)
	if !ok {
		return nil
	}
	since, _ := strconv.Atoi(c.Query("since"))
	var resp fiber.Map
	withCobrowse(func(time.Time) {
		s := cobrowse.m[c.Params("sid")]
		if s == nil || s.AdminID != admin.ID {
			return
		}
		resp = fiber.Map{"status": s.Status, "end_reason": s.EndReason, "html_seq": s.HTMLSeq, "state": s.State}
		if s.Status == "active" && s.HTMLSeq > since {
			resp["html"], resp["head"] = s.HTML, s.Head
		}
	})
	if resp == nil {
		return fail(c, 404, "ไม่พบการดูหน้าจอนี้")
	}
	return c.JSON(resp)
}

func stopCobrowse(c *fiber.Ctx, byAdmin bool) error {
	u := current(c)
	var ended *cobrowseSession
	found := false
	withCobrowse(func(time.Time) {
		s := cobrowse.m[c.Params("sid")]
		if s == nil || (byAdmin && s.AdminID != u.ID) || (!byAdmin && s.UserID != u.ID) {
			return
		}
		found = true
		if s.Status == "active" {
			ended = s
		}
		if s.Status == "pending" || s.Status == "active" {
			s.Status, s.EndReason = "ended", "admin"
			if !byAdmin {
				s.EndReason = "user"
			}
			s.Head, s.HTML = "", ""
		}
	})
	if !found {
		return fail(c, 404, "ไม่พบการดูหน้าจอนี้")
	}
	if ended != nil {
		logCobrowseEnd(ended)
	}
	return c.JSON(fiber.Map{"ok": true})
}

// POST /api/admin/cobrowse/:sid/stop
func adminStopCobrowse(c *fiber.Ctx) error {
	if _, ok := requireAdmin(c); !ok {
		return nil
	}
	return stopCobrowse(c, true)
}

// POST /api/cobrowse/:sid/stop
func userStopCobrowse(c *fiber.Ctx) error { return stopCobrowse(c, false) }

// POST /api/cobrowse/:sid/respond {accept}
func userRespondCobrowse(c *fiber.Ctx) error {
	u := current(c)
	var in struct {
		Accept bool `json:"accept"`
	}
	if c.BodyParser(&in) != nil {
		return fail(c, 400, "ข้อมูลไม่ถูกต้อง")
	}
	var started *cobrowseSession
	found := false
	withCobrowse(func(now time.Time) {
		s := cobrowse.m[c.Params("sid")]
		if s == nil || s.UserID != u.ID || s.Status != "pending" {
			return
		}
		found = true
		if in.Accept {
			s.Status, s.Started, s.LastFrame = "active", now, now
			started = s
		} else {
			s.Status, s.EndReason = "declined", "user"
		}
	})
	if !found {
		return fail(c, 404, "คำขอนี้หมดอายุแล้ว")
	}
	if started != nil {
		insertMessage(u.ID, started.AdminID, true, "system", "อนุญาตให้ "+started.AdminName+" ดูหน้าจอ (เฉพาะหน้าเว็บสมุดฝึกงาน)")
	}
	return c.JSON(fiber.Map{"ok": true})
}

// POST /api/cobrowse/:sid/frame {head?, html?, state}
func userCobrowseFrame(c *fiber.Ctx) error {
	u := current(c)
	var in struct {
		Head  string          `json:"head"`
		HTML  *string         `json:"html"`
		State json.RawMessage `json:"state"`
	}
	if c.BodyParser(&in) != nil {
		return fail(c, 400, "ข้อมูลไม่ถูกต้อง")
	}
	if (in.HTML != nil && len(*in.HTML) > cobrowseMaxHTML) || len(in.Head) > 200000 || len(in.State) > 4000 {
		return fail(c, 413, "หน้าจอใหญ่เกินไป")
	}
	status := ""
	withCobrowse(func(now time.Time) {
		s := cobrowse.m[c.Params("sid")]
		if s == nil || s.UserID != u.ID {
			return
		}
		status = s.Status
		if s.Status != "active" {
			return
		}
		s.LastFrame = now
		if in.Head != "" {
			s.Head = in.Head
		}
		if in.HTML != nil {
			s.HTML = *in.HTML
			s.HTMLSeq++
		}
		if len(in.State) > 0 {
			s.State = in.State
			s.StateSeq++
		}
	})
	if status == "" {
		return fail(c, 404, "ไม่พบการดูหน้าจอนี้")
	}
	return c.JSON(fiber.Map{"status": status})
}
