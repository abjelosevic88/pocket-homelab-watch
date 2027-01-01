package server

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/abjelosevic88/pocket-homelab-watch/internal/jellyfin"
	"github.com/abjelosevic88/pocket-homelab-watch/internal/store"
)

func TestStaleBackgroundProgressGuard(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "watch.db"), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	u := &store.User{Email: "aleks@example.com", Name: "Aleksandar", PasswordHash: "hash", Role: "admin"}
	if err := st.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	itemID := "c90ea646c1b041696ff2cc11beaa9785"
	if err := st.UpsertNativeItem(ctx, &store.NativeItem{
		ID:           itemID,
		Type:         "Movie",
		Name:         "Obsession",
		SortName:     "obsession",
		RunTimeTicks: 6519 * jellyfin.Ticks,
	}); err != nil {
		t.Fatal(err)
	}

	srv := &Server{store: st}
	ios := &nativeBackend{s: srv, u: u, account: "Aleksandar", clientKey: "ios-device-1", clientName: "Pocket Homelab"}
	tv := &nativeBackend{s: srv, u: u, account: "Aleksandar", clientKey: "wholphin-tv-1", clientName: "Wholphin"}

	// 1. iOS starts watching Obsession and reaches 25m (1500s).
	if ok, err := ios.reportChecked(ctx, "", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-ios-1",
		"PositionTicks": int64(1500) * jellyfin.Ticks,
	}); err != nil || !ok {
		t.Fatalf("ios start failed: ok=%v err=%v", ok, err)
	}
	if ok, err := ios.reportChecked(ctx, "Progress", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-ios-1",
		"PositionTicks": int64(1500) * jellyfin.Ticks,
	}); err != nil || !ok {
		t.Fatalf("ios progress failed: ok=%v err=%v", ok, err)
	}

	// 2. Wholphin takes over on TV, watches to 1:09:55 (4195s), and stops.
	if ok, err := tv.reportChecked(ctx, "", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-tv-1",
		"PositionTicks": int64(1500) * jellyfin.Ticks,
	}); err != nil || !ok {
		t.Fatalf("tv start failed: ok=%v err=%v", ok, err)
	}
	if ok, err := tv.reportChecked(ctx, "Stopped", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-tv-1",
		"PositionTicks": int64(4195) * jellyfin.Ticks,
	}); err != nil || !ok {
		t.Fatalf("tv stop failed: ok=%v err=%v", ok, err)
	}
	if got := st.GetNativeUserData(ctx, u.ID, itemID).PositionTicks; got != 4195*jellyfin.Ticks {
		t.Fatalf("expected 4195s saved, got %ds", got/jellyfin.Ticks)
	}

	// 3. Five minutes later, iOS wakes up in background and sends stale Progress + UserData at 1500s.
	if ok, err := ios.reportChecked(ctx, "Progress", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-ios-1",
		"PositionTicks": int64(1500) * jellyfin.Ticks,
		"IsPaused":      true,
	}); err != nil || ok {
		t.Fatalf("expected stale iOS Progress to be ignored, got ok=%v err=%v", ok, err)
	}
	if err := ios.SaveUserData(ctx, itemID, map[string]any{
		"PlaybackPositionTicks": int64(1500) * jellyfin.Ticks,
		"Played":                false,
	}); err != nil {
		t.Fatalf("SaveUserData returned err: %v", err)
	}
	if got := st.GetNativeUserData(ctx, u.ID, itemID).PositionTicks; got != 4195*jellyfin.Ticks {
		t.Fatalf("stale iOS wake-up clobbered position: want 4195s, got %ds", got/jellyfin.Ticks)
	}

	// 4. Legitimate backward seek on the owning TV session still works.
	if ok, err := tv.reportChecked(ctx, "Progress", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-tv-1",
		"PositionTicks": int64(3600) * jellyfin.Ticks,
	}); err != nil || !ok {
		t.Fatalf("expected owner backward seek to succeed: ok=%v err=%v", ok, err)
	}
	if got := st.GetNativeUserData(ctx, u.ID, itemID).PositionTicks; got != 3600*jellyfin.Ticks {
		t.Fatalf("expected 3600s after backward seek, got %ds", got/jellyfin.Ticks)
	}

	// 5. If the user deliberately starts watching again on iOS (new /Sessions/Playing), iOS becomes owner.
	if ok, err := ios.reportChecked(ctx, "", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-ios-2",
		"PositionTicks": int64(3600) * jellyfin.Ticks,
	}); err != nil || !ok {
		t.Fatalf("new iOS start failed: ok=%v err=%v", ok, err)
	}
	if ok, err := ios.reportChecked(ctx, "Progress", map[string]any{
		"ItemId":        itemID,
		"PlaySessionId": "sess-ios-2",
		"PositionTicks": int64(3900) * jellyfin.Ticks,
	}); err != nil || !ok {
		t.Fatalf("new iOS progress failed: ok=%v err=%v", ok, err)
	}
	if got := st.GetNativeUserData(ctx, u.ID, itemID).PositionTicks; got != 3900*jellyfin.Ticks {
		t.Fatalf("expected 3900s from new iOS session, got %ds", got/jellyfin.Ticks)
	}
}
