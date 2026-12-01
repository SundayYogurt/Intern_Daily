package main

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v2"
)

// Two-way admin <-> user chat (one conversation per user, any admin can answer)
// and announcements from admins to everyone, students or mentors.

func migrateMessages() error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS messages (
		id BIGSERIAL PRIMARY KEY,
		user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		sender_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
		from_admin BOOLEAN NOT NULL,
		kind TEXT NOT NULL DEFAULT 'text',
		body TEXT NOT NULL,
		created_at TEXT NOT NULL,
		read_at TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS messages_user_idx ON messages(user_id, id);
	CREATE TABLE IF NOT EXISTS announcements (
		id BIGSERIAL PRIMARY KEY,
		sender_id BIGINT REFERENCES users(id) ON DELETE SET NULL,
		audience TEXT NOT NULL DEFAULT 'all',
		body TEXT NOT NULL,
		created_at TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS announcement_reads (
		announcement_id BIGINT NOT NULL REFERENCES announcements(id) ON DELETE CASCADE,
		user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		PRIMARY KEY (announcement_id, user_id)
	);`)
	return err
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }

type chatMessage struct {
	ID         int64  `json:"id"`
	FromAdmin  bool   `json:"from_admin"`
	SenderName string `json:"sender_name"`
	Kind       string `json:"kind"`
	Body       string `json:"body"`
	CreatedAt  string `json:"created_at"`
	ReadAt     string `json:"read_at"`
}

type announcement struct {
	ID         int64  `json:"id"`
	Audience   string `json:"audience"`
	SenderName string `json:"sender_name"`
	Body       string `json:"body"`
	CreatedAt  string `json:"created_at"`
	Read       bool   `json:"read"`
}

func cleanBody(s string, max int) (string, string) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r", ""))
	if s == "" {
		return "", "พิมพ์ข้อความก่อนส่ง"
	}
	if utf8.RuneCountInString(s) > max {
		return "", fmt.Sprintf("ข้อความยาวเกิน %d ตัวอักษร", max)
	}
	return s, ""
}

func insertMessage(userID, senderID int64, fromAdmin bool, kind, body string) error {
	_, err := db.Exec(`INSERT INTO messages(user_id,sender_id,from_admin,kind,body,created_at) VALUES(?,?,?,?,?,?)`, userID, senderID, fromAdmin, kind, body, nowUTC())
	return err
}

func loadMessages(userID int64) ([]chatMessage, error) {
	rows, err := db.Query(`SELECT * FROM (SELECT m.id, m.from_admin, COALESCE(u.name,''), m.kind, m.body, m.created_at, m.read_at
		FROM messages m LEFT JOIN users u ON u.id=m.sender_id WHERE m.user_id=? ORDER BY m.id DESC LIMIT 200) t ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []chatMessage{}
	for rows.Next() {
		var m chatMessage
		if err = rows.Scan(&m.ID, &m.FromAdmin, &m.SenderName, &m.Kind, &m.Body, &m.CreatedAt, &m.ReadAt); err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

func announcementsFor(u User) ([]announcement, error) {
	rows, err := db.Query(`SELECT a.id, a.audience, COALESCE(s.name,''), a.body, a.created_at,
		EXISTS (SELECT 1 FROM announcement_reads r WHERE r.announcement_id=a.id AND r.user_id=?)
		FROM announcements a LEFT JOIN users s ON s.id=a.sender_id
		WHERE a.audience='all' OR a.audience=? ORDER BY a.id DESC LIMIT 30`, u.ID, u.Role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []announcement{}
	for rows.Next() {
		var a announcement
		if err = rows.Scan(&a.ID, &a.Audience, &a.SenderName, &a.Body, &a.CreatedAt, &a.Read); err != nil {
			return nil, err
		}
		list = append(list, a)
	}
	return list, rows.Err()
}

// GET /api/inbox — the signed-in user's chat, announcements, unread counts and any
// screen-view request waiting for their answer. Polled by the client.
func inbox(c *fiber.Ctx) error {
	u := current(c)
	msgs, err := loadMessages(u.ID)
	if err != nil {
		return fail(c, 500, "โหลดข้อความไม่สำเร็จ")
	}
	anns, err := announcementsFor(u)
	if err != nil {
		return fail(c, 500, "โหลดประกาศไม่สำเร็จ")
	}
	unreadMsgs, unreadAnns := 0, 0
	for _, m := range msgs {
		if m.FromAdmin && m.ReadAt == "" {
			unreadMsgs++
		}
	}
	for _, a := range anns {
		if !a.Read {
			unreadAnns++
		}
	}
	resp := fiber.Map{"messages": msgs, "announcements": anns, "unread_messages": unreadMsgs, "unread_announcements": unreadAnns, "cobrowse": cobrowseForUser(u.ID)}
	if u.IsAdmin {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM messages WHERE from_admin=false AND read_at=''`).Scan(&n)
		resp["admin_unread"] = n
	}
	return c.JSON(resp)
}

// POST /api/messages {body} — user writes to the admins.
func sendUserMessage(c *fiber.Ctx) error {
	u := current(c)
	var in struct {
		Body string `json:"body"`
	}
	if c.BodyParser(&in) != nil {
		return fail(c, 400, "ข้อมูลไม่ถูกต้อง")
	}
	body, msg := cleanBody(in.Body, 2000)
	if msg != "" {
		return fail(c, 400, msg)
	}
	if !aiAllowKey("msg:"+strconv.FormatInt(u.ID, 10), 30, 5*time.Minute) {
		return fail(c, 429, "ส่งข้อความถี่เกินไป กรุณารอสักครู่")
	}
	if err := insertMessage(u.ID, u.ID, false, "text", body); err != nil {
		return fail(c, 500, "ส่งข้อความไม่สำเร็จ")
	}
	return c.JSON(fiber.Map{"ok": true})
}

// POST /api/inbox/read — mark admin messages and announcements as read.
func markInboxRead(c *fiber.Ctx) error {
	u := current(c)
	db.Exec(`UPDATE messages SET read_at=? WHERE user_id=? AND from_admin=true AND read_at=''`, nowUTC(), u.ID)
	db.Exec(`INSERT INTO announcement_reads(announcement_id,user_id)
		SELECT a.id, ? FROM announcements a WHERE (a.audience='all' OR a.audience=?) ON CONFLICT DO NOTHING`, u.ID, u.Role)
	return c.JSON(fiber.Map{"ok": true})
}

// ---- Admin side -----------------------------------------------------------------

func requireAdmin(c *fiber.Ctx) (User, bool) {
	u := current(c)
	if !u.IsAdmin {
		fail(c, 403, "เฉพาะผู้ดูแลระบบ")
		return u, false
	}
	return u, true
}

// GET /api/admin/conversations
func adminConversations(c *fiber.Ctx) error {
	if _, ok := requireAdmin(c); !ok {
		return nil
	}
	rows, err := db.Query(`SELECT u.id, u.name, u.email, u.role,
		COALESCE((SELECT body FROM messages m WHERE m.user_id=u.id ORDER BY id DESC LIMIT 1),''),
		COALESCE((SELECT created_at FROM messages m WHERE m.user_id=u.id ORDER BY id DESC LIMIT 1),''),
		(SELECT COUNT(*) FROM messages m WHERE m.user_id=u.id AND m.from_admin=false AND m.read_at='')
		FROM users u WHERE EXISTS (SELECT 1 FROM messages m WHERE m.user_id=u.id)
		ORDER BY 6 DESC`)
	if err != nil {
		return fail(c, 500, "โหลดบทสนทนาไม่สำเร็จ")
	}
	defer rows.Close()
	type conv struct {
		UserID   int64  `json:"user_id"`
		Name     string `json:"name"`
		Email    string `json:"email"`
		Role     string `json:"role"`
		LastBody string `json:"last_body"`
		LastAt   string `json:"last_at"`
		Unread   int    `json:"unread"`
	}
	list := []conv{}
	for rows.Next() {
		var v conv
		if err = rows.Scan(&v.UserID, &v.Name, &v.Email, &v.Role, &v.LastBody, &v.LastAt, &v.Unread); err != nil {
			return fail(c, 500, "โหลดบทสนทนาไม่สำเร็จ")
		}
		v.LastBody = truncateRunes(oneLine(v.LastBody), 80)
		list = append(list, v)
	}
	return c.JSON(fiber.Map{"conversations": list})
}

func paramUserID(c *fiber.Ctx) (int64, error) {
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return 0, err
	}
	var exists bool
	if db.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE id=?)`, id).Scan(&exists) != nil || !exists {
		return 0, fmt.Errorf("not found")
	}
	return id, nil
}

// GET /api/admin/messages/:id — conversation with one user; marks their messages read.
func adminGetMessages(c *fiber.Ctx) error {
	if _, ok := requireAdmin(c); !ok {
		return nil
	}
	id, err := paramUserID(c)
	if err != nil {
		return fail(c, 404, "ไม่พบผู้ใช้")
	}
	db.Exec(`UPDATE messages SET read_at=? WHERE user_id=? AND from_admin=false AND read_at=''`, nowUTC(), id)
	msgs, err := loadMessages(id)
	if err != nil {
		return fail(c, 500, "โหลดข้อความไม่สำเร็จ")
	}
	return c.JSON(fiber.Map{"messages": msgs, "cobrowse": cobrowseForAdmin(id)})
}

// POST /api/admin/messages/:id {body}
func adminSendMessage(c *fiber.Ctx) error {
	admin, ok := requireAdmin(c)
	if !ok {
		return nil
	}
	id, err := paramUserID(c)
	if err != nil {
		return fail(c, 404, "ไม่พบผู้ใช้")
	}
	var in struct {
		Body string `json:"body"`
	}
	if c.BodyParser(&in) != nil {
		return fail(c, 400, "ข้อมูลไม่ถูกต้อง")
	}
	body, msg := cleanBody(in.Body, 2000)
	if msg != "" {
		return fail(c, 400, msg)
	}
	if err = insertMessage(id, admin.ID, true, "text", body); err != nil {
		return fail(c, 500, "ส่งข้อความไม่สำเร็จ")
	}
	return c.JSON(fiber.Map{"ok": true})
}

// GET /api/admin/announcements
func adminListAnnouncements(c *fiber.Ctx) error {
	if _, ok := requireAdmin(c); !ok {
		return nil
	}
	rows, err := db.Query(`SELECT a.id, a.audience, COALESCE(s.name,''), a.body, a.created_at,
		(SELECT COUNT(*) FROM announcement_reads r WHERE r.announcement_id=a.id)
		FROM announcements a LEFT JOIN users s ON s.id=a.sender_id ORDER BY a.id DESC LIMIT 50`)
	if err != nil {
		return fail(c, 500, "โหลดประกาศไม่สำเร็จ")
	}
	defer rows.Close()
	type item struct {
		announcement
		Reads int `json:"reads"`
	}
	list := []item{}
	for rows.Next() {
		var a item
		if err = rows.Scan(&a.ID, &a.Audience, &a.SenderName, &a.Body, &a.CreatedAt, &a.Reads); err != nil {
			return fail(c, 500, "โหลดประกาศไม่สำเร็จ")
		}
		list = append(list, a)
	}
	return c.JSON(fiber.Map{"announcements": list})
}

// POST /api/admin/announcements {body, audience}
func adminCreateAnnouncement(c *fiber.Ctx) error {
	admin, ok := requireAdmin(c)
	if !ok {
		return nil
	}
	var in struct {
		Body     string `json:"body"`
		Audience string `json:"audience"`
	}
	if c.BodyParser(&in) != nil {
		return fail(c, 400, "ข้อมูลไม่ถูกต้อง")
	}
	if in.Audience != "all" && in.Audience != "student" && in.Audience != "mentor" {
		return fail(c, 400, "กลุ่มผู้รับไม่ถูกต้อง")
	}
	body, msg := cleanBody(in.Body, 3000)
	if msg != "" {
		return fail(c, 400, msg)
	}
	if _, err := db.Exec(`INSERT INTO announcements(sender_id,audience,body,created_at) VALUES(?,?,?,?)`, admin.ID, in.Audience, body, nowUTC()); err != nil {
		return fail(c, 500, "ส่งประกาศไม่สำเร็จ")
	}
	return c.JSON(fiber.Map{"ok": true})
}

// DELETE /api/admin/announcements/:id
func adminDeleteAnnouncement(c *fiber.Ctx) error {
	if _, ok := requireAdmin(c); !ok {
		return nil
	}
	id, err := strconv.ParseInt(c.Params("id"), 10, 64)
	if err != nil {
		return fail(c, 400, "ไม่พบประกาศ")
	}
	db.Exec(`DELETE FROM announcements WHERE id=?`, id)
	return c.JSON(fiber.Map{"ok": true})
}

var keyLimiter = struct {
	sync.Mutex
	hits map[string][]time.Time
}{hits: map[string][]time.Time{}}

// aiAllowKey is a small sliding-window limiter keyed by any string.
func aiAllowKey(key string, limit int, window time.Duration) bool {
	keyLimiter.Lock()
	defer keyLimiter.Unlock()
	now := time.Now()
	kept := keyLimiter.hits[key][:0]
	for _, t := range keyLimiter.hits[key] {
		if now.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		keyLimiter.hits[key] = kept
		return false
	}
	keyLimiter.hits[key] = append(kept, now)
	return true
}
