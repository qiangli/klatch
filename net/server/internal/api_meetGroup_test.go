package databag

import (
	"databag/internal/store"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

func TestMeetGroupLinksThroughVerifiedIdentity(t *testing.T) {
	t.Setenv(SSOSecretEnv, ssoTestSecret)
	resetRoster(t)
	const owner, member, outsider = "relayowner@example.com", "relaymember@example.com", "relayoutside@example.com"
	pushRoster(t, owner, member)
	group := getStrConfigValue(CNFSSOTeamChannel, "")
	if group == "" {
		t.Fatal("team group was not provisioned")
	}
	var upstream atomic.Int32
	meet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream.Add(1)
		user, ok := verifyOutpostIdentity(r, []byte(ssoTestSecret), time.Now().Unix())
		if !ok || (user != owner && user != member) || r.URL.Path != "/api/klatch/rooms/room-fixture" {
			t.Errorf("wrong forwarded identity or room: %q %q", user, r.URL.Path)
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"events":[],"next":1}`)
	}))
	defer meet.Close()
	t.Setenv("KLATCH_MEET_URL", meet.URL)
	call := func(method, member, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/meet/groups/"+group+"/messages?after=1&wait=1", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		signOutpost(r, ssoTestSecret, member, "user", "/klatch", time.Now().Unix())
		w := httptest.NewRecorder()
		MeetGroupMessages(w, mux.SetURLVars(r, map[string]string{"group": group}))
		return w
	}
	for _, tc := range []struct {
		method, member, body string
		code                 int
	}{
		{"POST", member, `{"text":"/link room-fixture"}`, 403},
		{"POST", owner, `{"text":"/link room-fixture"}`, 200},
		{"GET", member, "", 200},
		{"POST", member, `{"text":"hello","request_id":"fixture"}`, 200},
		{"GET", outsider, "", 403},
		{"POST", outsider, `{"text":"refused","request_id":"outsider"}`, 403},
	} {
		w := call(tc.method, tc.member, tc.body)
		if w.Code != tc.code {
			t.Fatalf("%s as %s: got %d, expected %d (%s)", tc.method, tc.member, w.Code, tc.code, w.Body)
		}
	}
	if count := upstream.Load(); count != 3 {
		t.Fatalf("expected exactly 3 authorized upstream requests, got %d", count)
	}
	var link store.MeetRoomLink
	if err := store.DB.First(&link, "room = ?", "room-fixture").Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.DB.Delete(&link) })
	slot, _, err := meetGroupMembership(group, owner)
	if err != nil {
		t.Fatal(err)
	}
	var ownerAccount store.Account
	if err := store.DB.First(&ownerAccount, slot.AccountID).Error; err != nil {
		t.Fatal(err)
	}
	agents := &teamAgents{tokens: map[string]string{}}
	defer agents.close()
	token, err := agents.agent(&ownerAccount)
	if err != nil {
		t.Fatal(err)
	}
	native, w, err := NewRequest("POST", "/content/channels/{channelID}/topics?agent="+token,
		&Subject{DataType: "superbasictopic", Data: `{"text":"separate topic"}`})
	if err != nil {
		t.Fatal(err)
	}
	AddChannelTopic(w, mux.SetURLVars(native, map[string]string{"channelID": group}))
	if w.Code != http.StatusConflict {
		t.Fatalf("native write to linked group: %d %s", w.Code, w.Body)
	}
	var topics int64
	if err := store.DB.Model(&store.Topic{}).Where("channel_id = ?", link.ChannelID).Count(&topics).Error; err != nil || topics != 0 {
		t.Fatalf("found %d topics in the linked group, %v", topics, err)
	}
}
