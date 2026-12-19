package gateway

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/gke-labs/kube-agents/a2a/lib"
)

func TestRoomKeyForConversation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		conv   string
		want   string
		wantOK bool
	}{
		{"slack:C01OPS001/1700000000.000100", "slack:C01OPS001", true},
		{"slack:C01OPS001/1700000000.000200", "slack:C01OPS001", true},
		{"slack:C01OPS001", "slack:C01OPS001", true},
		{"slack:dm/D01JUSTIN/1700000000.000100", "slack:dm/D01JUSTIN", true},
		{"slack:dm/D01JUSTIN", "slack:dm/D01JUSTIN", true},
		{"gchat:spaces/AAA/threads/BBB", "gchat:spaces/AAA", true},
		{"gchat:dm/spaces/AAA/threads/BBB", "gchat:spaces/AAA", true},
		{"gchat:dm/spaces/AAA", "gchat:spaces/AAA", true},
		{"gchat:space/spaces/AAA", "gchat:spaces/AAA", true},
		{"gchat:spaces/AAA", "gchat:spaces/AAA", true},
		{"teams:19:abc@thread.tacv2;messageid=123", "teams:19:abc@thread.tacv2", true},
		{"teams:19:abc@thread.tacv2", "teams:19:abc@thread.tacv2", true},
		// Non-room surfaces rejected.
		{"discord:g1/c1", "", false},
		{"a2a:caller:ctx", "", false},
		{"console:tok", "", false},
		{"trigger:id", "", false},
		{"inject:k", "", false},
		// Empty and malformed keys rejected.
		{"", "", false},
		{"slack:", "", false},
		{"slack:/123", "", false},
		{"slack:C1/", "", false},
		{"slack:C1/a/b", "", false},
		{"slack:dm", "", false},
		{"slack:dm/", "", false},
		{"slack:dm//123", "", false},
		{"slack:dm/D1/", "", false},
		{"gchat:", "", false},
		{"gchat:spaces/", "", false},
		{"gchat:spaces/AAA/threads/", "", false},
		{"gchat:bogus", "", false},
		{"teams:", "", false},
		{"teams:;messageid=123", "", false},
	}
	for _, tc := range cases {
		got, ok := roomKeyForConversation(tc.conv)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("roomKeyForConversation(%q) = (%q, %v), want (%q, %v)", tc.conv, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestFromEnvRoomWorkspaceValidation(t *testing.T) {
	setBaseEnv(t)
	cfg, err := FromEnv()
	if err != nil {
		t.Fatalf("FromEnv(default): %v", err)
	}
	if cfg.RoomWorkspace {
		t.Fatal("RoomWorkspace = true by default, want false")
	}

	t.Setenv(envRoomWorkspace, "false")
	cfg, err = FromEnv()
	if err != nil || cfg.RoomWorkspace {
		t.Fatalf("FromEnv(false) = (%v, %v), want (false, nil)", cfg, err)
	}

	t.Setenv(envRoomWorkspace, "true")
	cfg, err = FromEnv()
	if err != nil || !cfg.RoomWorkspace {
		t.Fatalf("FromEnv(true) = (%v, %v), want (true, nil)", cfg, err)
	}

	for _, bad := range []string{"1", "yes", "TRUE", "tru"} {
		t.Setenv(envRoomWorkspace, bad)
		if _, err := FromEnv(); err == nil {
			t.Errorf("FromEnv(%q) succeeded, want validation error", bad)
		}
	}
}

type memRoomEntry struct {
	data    []byte
	rev     uint64
	created time.Time
}

type memRoomStore struct {
	mu      sync.Mutex
	entries map[string]memRoomEntry
	now     func() time.Time
	seq     uint64
	updateE error
}

func newMemRoomStore(now func() time.Time) *memRoomStore {
	return &memRoomStore{entries: map[string]memRoomEntry{}, now: now}
}

func (s *memRoomStore) Get(_ context.Context, key string) ([]byte, uint64, time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if !ok {
		return nil, 0, time.Time{}, false, nil
	}
	return append([]byte(nil), e.data...), e.rev, e.created, true, nil
}

func (s *memRoomStore) Create(_ context.Context, key string, data []byte) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.entries[key]; exists {
		return 0, jetstream.ErrKeyExists
	}
	s.seq++
	s.entries[key] = memRoomEntry{data: append([]byte(nil), data...), rev: s.seq, created: s.now()}
	return s.seq, nil
}

func (s *memRoomStore) Update(_ context.Context, key string, data []byte, expectedRev uint64) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updateE != nil {
		return 0, s.updateE
	}
	e, ok := s.entries[key]
	if !ok || e.rev != expectedRev {
		return 0, jetstream.ErrKeyRevisionMismatch
	}
	s.seq++
	s.entries[key] = memRoomEntry{data: append([]byte(nil), data...), rev: s.seq, created: s.now()}
	return s.seq, nil
}

func (s *memRoomStore) Put(_ context.Context, key string, data []byte) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	s.entries[key] = memRoomEntry{data: append([]byte(nil), data...), rev: s.seq, created: s.now()}
	return s.seq, nil
}

func roomAskMsg(op, task, rev, force string, data []byte) *nats.Msg {
	m := nats.NewMsg("")
	m.Header.Set(lib.RoomWorkspaceHeaderOp, op)
	m.Header.Set(lib.RoomWorkspaceHeaderTask, task)
	if rev != "" {
		m.Header.Set(lib.RoomWorkspaceHeaderRev, rev)
	}
	if force != "" {
		m.Header.Set(lib.RoomWorkspaceHeaderForce, force)
	}
	m.Data = data
	return m
}

func TestSubmitTurnAttachesRoomWorkspacePartOnlyForQualifyingRooms(t *testing.T) {
	t.Parallel()

	t.Run("flag on attaches for slack room and skips discord", func(t *testing.T) {
		t.Parallel()
		c := startCredRig(t, func(cfg *Config) { cfg.RoomWorkspace = true })

		_, slackParts := c.coldTurn(t, "slack:C01ROOM/1700.01", "chat-room-0101")
		if ok, err := lib.HasRoomWorkspacePart(slackParts); err != nil || !ok {
			t.Fatalf("slack turn HasRoomWorkspacePart = (%v, %v), want (true, nil)", ok, err)
		}

		_, discordParts := c.coldTurn(t, "discord:g1/t-room-skip", "chat-room-0102")
		if ok, err := lib.HasRoomWorkspacePart(discordParts); err != nil || ok {
			t.Fatalf("discord turn HasRoomWorkspacePart = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("flag off attaches nothing", func(t *testing.T) {
		t.Parallel()
		c := startCredRig(t, func(cfg *Config) { cfg.RoomWorkspace = false })

		_, slackParts := c.coldTurn(t, "slack:C01ROOM/1700.02", "chat-room-0103")
		if ok, err := lib.HasRoomWorkspacePart(slackParts); err != nil || ok {
			t.Fatalf("flag-off slack turn HasRoomWorkspacePart = (%v, %v), want (false, nil)", ok, err)
		}
	})
}

func TestRoomWorkspaceHydrateFlushCASAndTouch(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	store := newMemRoomStore(clock)

	c := startCredRig(t, func(cfg *Config) { cfg.RoomWorkspace = true })
	c.g.roomStore = store
	c.g.roomNow = clock

	// Two threads in the same Slack room share one KV key; another room is isolated.
	task1, _ := c.coldTurn(t, "slack:C01OPS/1700.1", "chat-room-0201")
	task2, _ := c.coldTurn(t, "slack:C01OPS/1700.2", "chat-room-0202")
	taskOther, _ := c.coldTurn(t, "slack:C02OTHER/1700.1", "chat-room-0203")

	// Empty hydrate returns Status: empty, Rev: 0.
	resp := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0201", roomAskMsg(lib.RoomWorkspaceOpHydrate, task1, "", "", nil))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusEmpty ||
		resp.Header.Get(lib.RoomWorkspaceHeaderRev) != "0" || len(resp.Data) != 0 {
		t.Fatalf("empty hydrate = status=%q rev=%q len=%d", resp.Header.Get(lib.RoomWorkspaceHeaderStatus), resp.Header.Get(lib.RoomWorkspaceHeaderRev), len(resp.Data))
	}

	// First flush with rev=0 creates rev 1.
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0201", roomAskMsg(lib.RoomWorkspaceOpFlush, task1, "0", "", []byte("tar-v1")))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		resp.Header.Get(lib.RoomWorkspaceHeaderRev) != "1" {
		t.Fatalf("create flush = status=%q rev=%q err=%q", resp.Header.Get(lib.RoomWorkspaceHeaderStatus), resp.Header.Get(lib.RoomWorkspaceHeaderRev), resp.Header.Get(lib.RoomWorkspaceHeaderError))
	}

	// Second thread in the same room sees tar-v1 at rev 1.
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0202", roomAskMsg(lib.RoomWorkspaceOpHydrate, task2, "", "", nil))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		resp.Header.Get(lib.RoomWorkspaceHeaderRev) != "1" || string(resp.Data) != "tar-v1" {
		t.Fatalf("thread2 hydrate = status=%q rev=%q data=%q", resp.Header.Get(lib.RoomWorkspaceHeaderStatus), resp.Header.Get(lib.RoomWorkspaceHeaderRev), resp.Data)
	}

	// Different room sees empty.
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0203", roomAskMsg(lib.RoomWorkspaceOpHydrate, taskOther, "", "", nil))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusEmpty {
		t.Fatalf("other room hydrate = %q, want empty", resp.Header.Get(lib.RoomWorkspaceHeaderStatus))
	}

	// Duplicate rev=0 create conflicts.
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0202", roomAskMsg(lib.RoomWorkspaceOpFlush, task2, "0", "", []byte("tar-conflict")))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusConflict {
		t.Fatalf("duplicate create status = %q, want conflict", resp.Header.Get(lib.RoomWorkspaceHeaderStatus))
	}

	// CAS update rev=1 -> rev=2 succeeds.
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0201", roomAskMsg(lib.RoomWorkspaceOpFlush, task1, "1", "", []byte("tar-v2")))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		resp.Header.Get(lib.RoomWorkspaceHeaderRev) != "2" {
		t.Fatalf("update flush = status=%q rev=%q", resp.Header.Get(lib.RoomWorkspaceHeaderStatus), resp.Header.Get(lib.RoomWorkspaceHeaderRev))
	}

	// Stale CAS update rev=1 conflicts.
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0202", roomAskMsg(lib.RoomWorkspaceOpFlush, task2, "1", "", []byte("tar-stale")))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusConflict {
		t.Fatalf("stale update status = %q, want conflict", resp.Header.Get(lib.RoomWorkspaceHeaderStatus))
	}

	// Force put overwrites regardless of rev.
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0202", roomAskMsg(lib.RoomWorkspaceOpFlush, task2, "1", lib.RoomWorkspaceForceTrue, []byte("tar-force")))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		resp.Header.Get(lib.RoomWorkspaceHeaderRev) != "3" {
		t.Fatalf("force flush = status=%q rev=%q", resp.Header.Get(lib.RoomWorkspaceHeaderStatus), resp.Header.Get(lib.RoomWorkspaceHeaderRev))
	}

	// Advance clock past TTL/2 (16 days): hydrate performs best-effort CAS touch bumping rev 3 -> 4.
	now = now.Add(16 * 24 * time.Hour)
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0201", roomAskMsg(lib.RoomWorkspaceOpHydrate, task1, "", "", nil))
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		resp.Header.Get(lib.RoomWorkspaceHeaderRev) != "4" || string(resp.Data) != "tar-force" {
		t.Fatalf("ttl-touch hydrate = status=%q rev=%q data=%q", resp.Header.Get(lib.RoomWorkspaceHeaderStatus), resp.Header.Get(lib.RoomWorkspaceHeaderRev), resp.Data)
	}

	// If best-effort CAS touch fails, hydrate still succeeds with the read rev.
	now = now.Add(16 * 24 * time.Hour)
	store.updateE = errors.New("touch error")
	resp = c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0201", roomAskMsg(lib.RoomWorkspaceOpHydrate, task1, "", "", nil))
	store.updateE = nil
	if resp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		resp.Header.Get(lib.RoomWorkspaceHeaderRev) != "4" || string(resp.Data) != "tar-force" {
		t.Fatalf("hydrate after touch error = status=%q rev=%q", resp.Header.Get(lib.RoomWorkspaceHeaderStatus), resp.Header.Get(lib.RoomWorkspaceHeaderRev))
	}
}

func TestRoomWorkspaceAskAuthAndValidationRefusals(t *testing.T) {
	t.Parallel()
	c := startCredRig(t, func(cfg *Config) { cfg.RoomWorkspace = true })
	c.g.roomStore = newMemRoomStore(time.Now)

	taskID, _ := c.coldTurn(t, "slack:C01SEC/1700.1", "chat-room-0301")
	discordTask, _ := c.coldTurn(t, "discord:g1/t-sec", "chat-room-0302")

	// Wrong pod refused with identical message as unknown task.
	wrongPod := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-9999", roomAskMsg(lib.RoomWorkspaceOpHydrate, taskID, "", "", nil))
	unknownTask := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0301", roomAskMsg(lib.RoomWorkspaceOpHydrate, "task-unknown", "", "", nil))
	if wrongPod.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusError ||
		wrongPod.Header.Get(lib.RoomWorkspaceHeaderError) != roomWorkspaceNotThisPods ||
		unknownTask.Header.Get(lib.RoomWorkspaceHeaderError) != roomWorkspaceNotThisPods {
		t.Fatalf("wrongPod=%q unknownTask=%q, want both %q", wrongPod.Header.Get(lib.RoomWorkspaceHeaderError), unknownTask.Header.Get(lib.RoomWorkspaceHeaderError), roomWorkspaceNotThisPods)
	}

	// Non-room surface refused.
	nonRoom := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0302", roomAskMsg(lib.RoomWorkspaceOpHydrate, discordTask, "", "", nil))
	if nonRoom.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusError ||
		nonRoom.Header.Get(lib.RoomWorkspaceHeaderError) != roomWorkspaceNotSurface {
		t.Fatalf("non-room status=%q err=%q", nonRoom.Header.Get(lib.RoomWorkspaceHeaderStatus), nonRoom.Header.Get(lib.RoomWorkspaceHeaderError))
	}

	// Oversize flush rejected before touching store.
	oversize := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0301", roomAskMsg(lib.RoomWorkspaceOpFlush, taskID, "0", "", bytes.Repeat([]byte("a"), lib.RoomWorkspaceMaxCompressedBytes+1)))
	if oversize.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusError ||
		oversize.Header.Get(lib.RoomWorkspaceHeaderError) != roomWorkspaceTooLarge {
		t.Fatalf("oversize status=%q err=%q", oversize.Header.Get(lib.RoomWorkspaceHeaderStatus), oversize.Header.Get(lib.RoomWorkspaceHeaderError))
	}

	// Malformed op / rev rejected.
	badOp := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0301", roomAskMsg("delete", taskID, "", "", nil))
	badRev := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0301", roomAskMsg(lib.RoomWorkspaceOpFlush, taskID, "not-a-num", "", nil))
	if badOp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusError ||
		badRev.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusError {
		t.Fatalf("malformed asks not rejected: op=%q rev=%q", badOp.Header.Get(lib.RoomWorkspaceHeaderStatus), badRev.Header.Get(lib.RoomWorkspaceHeaderStatus))
	}

	// Cold pod before PodName stored returns retry.
	rec, _ := c.g.reg.Get(context.Background(), "slack:C01SEC/1700.1")
	rec.PodName = ""
	if err := c.g.reg.Put(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	early := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0301", roomAskMsg(lib.RoomWorkspaceOpHydrate, taskID, "", "", nil))
	if early.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusRetry {
		t.Fatalf("early ask status = %q, want retry", early.Header.Get(lib.RoomWorkspaceHeaderStatus))
	}
	rec.PodName = "chat-room-0301"
	rec.ActiveTask.Detached = true
	if err := c.g.reg.Put(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	ended := c.g.handleRoomWorkspaceAsk(context.Background(), "chat-room-0301", roomAskMsg(lib.RoomWorkspaceOpHydrate, taskID, "", "", nil))
	if ended.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusError ||
		ended.Header.Get(lib.RoomWorkspaceHeaderError) != roomWorkspaceTurnEnded {
		t.Fatalf("detached turn status=%q err=%q", ended.Header.Get(lib.RoomWorkspaceHeaderStatus), ended.Header.Get(lib.RoomWorkspaceHeaderError))
	}
}

func TestRoomWorkspaceAskOverRealBusRespectsReplyNamespace(t *testing.T) {
	t.Parallel()
	c := startCredRig(t, func(cfg *Config) { cfg.RoomWorkspace = true })
	// Provision ROOM_WORKSPACES bucket on the rig's embedded JetStream server.
	_, err := c.g.client.JetStream().CreateKeyValue(context.Background(), jetstream.KeyValueConfig{
		Bucket:       lib.RoomWorkspacesBucket,
		History:      1,
		MaxValueSize: lib.RoomWorkspaceMaxCompressedBytes,
	})
	if err != nil {
		t.Fatalf("create ROOM_WORKSPACES bucket: %v", err)
	}

	const pod = "chat-room-0401"
	taskID, _ := c.coldTurn(t, "slack:C01BUS/1700.1", pod)

	nc, err := nats.Connect(c.url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()

	// Foreign reply namespace: dropped unanswered.
	otherReply := lib.RoomWorkspaceReplySubject("chat-room-9999", "r1")
	otherSub, err := nc.SubscribeSync(otherReply)
	if err != nil {
		t.Fatal(err)
	}
	badReq := roomAskMsg(lib.RoomWorkspaceOpHydrate, taskID, "", "", nil)
	badReq.Subject = lib.RoomWorkspaceAskSubject(pod)
	badReq.Reply = otherReply
	if err := nc.PublishMsg(badReq); err != nil {
		t.Fatal(err)
	}
	_ = nc.Flush()
	if m, err := otherSub.NextMsg(500 * time.Millisecond); err == nil {
		t.Fatalf("gateway answered on foreign reply subject: %+v", m)
	}

	// Own reply namespace: round-trip flush + hydrate against real JetStream KV.
	reply := lib.RoomWorkspaceReplySubject(pod, "r2")
	sub, err := nc.SubscribeSync(reply)
	if err != nil {
		t.Fatal(err)
	}
	var flushResp *nats.Msg
	waitFor(t, "room workspace flush answer", func() bool {
		req := roomAskMsg(lib.RoomWorkspaceOpFlush, taskID, "0", "", []byte("real-kv-archive"))
		req.Subject = lib.RoomWorkspaceAskSubject(pod)
		req.Reply = reply
		if err := nc.PublishMsg(req); err != nil {
			return false
		}
		m, err := sub.NextMsg(time.Second)
		if err != nil {
			return false
		}
		flushResp = m
		return true
	})
	if flushResp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		flushResp.Header.Get(lib.RoomWorkspaceHeaderRev) == "" {
		t.Fatalf("real-KV flush resp: status=%q rev=%q err=%q", flushResp.Header.Get(lib.RoomWorkspaceHeaderStatus), flushResp.Header.Get(lib.RoomWorkspaceHeaderRev), flushResp.Header.Get(lib.RoomWorkspaceHeaderError))
	}

	hydReq := roomAskMsg(lib.RoomWorkspaceOpHydrate, taskID, "", "", nil)
	hydReq.Subject = lib.RoomWorkspaceAskSubject(pod)
	hydReq.Reply = reply
	if err := nc.PublishMsg(hydReq); err != nil {
		t.Fatal(err)
	}
	hydResp, err := sub.NextMsg(5 * time.Second)
	if err != nil {
		t.Fatalf("hydrate answer: %v", err)
	}
	if hydResp.Header.Get(lib.RoomWorkspaceHeaderStatus) != lib.RoomWorkspaceStatusOK ||
		string(hydResp.Data) != "real-kv-archive" {
		t.Fatalf("real-KV hydrate resp: status=%q data=%q", hydResp.Header.Get(lib.RoomWorkspaceHeaderStatus), hydResp.Data)
	}
}
