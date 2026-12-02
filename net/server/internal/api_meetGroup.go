package databag

import (
	"bytes"
	"databag/internal/store"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"gorm.io/gorm"
)

var meetRoomRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
var errMeetGroupTopic = errors.New("use the linked Meet group endpoint for room messages")

var meetGroupClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type meetGroupPost struct {
	Text      string `json:"text"`
	RequestID string `json:"request_id"`
}

// MeetGroupMessages exposes a linked group's authoritative transcript through
// the Klatch app proxy. An SSO account needs membership in both applications.
func MeetGroupMessages(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	base, err := url.Parse(strings.TrimSpace(os.Getenv("KLATCH_MEET_URL")))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" ||
		base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		ErrResponse(w, http.StatusServiceUnavailable, errors.New("Meet relay is unavailable"))
		return
	}
	member, ok := verifyOutpostIdentity(r, ssoSecret(), time.Now().Unix())
	if !ok {
		ErrResponse(w, http.StatusForbidden, errors.New("group unavailable to this member"))
		return
	}
	slot, owner, err := meetGroupMembership(mux.Vars(r)["group"], member)
	if err != nil {
		ErrResponse(w, http.StatusForbidden, errors.New("group unavailable to this member"))
		return
	}
	var post *meetGroupPost
	if r.Method == http.MethodPost {
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType != "application/json" {
			ErrResponse(w, http.StatusUnsupportedMediaType, errors.New("expected a JSON message"))
			return
		}
		post = new(meetGroupPost)
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		if err := json.NewDecoder(r.Body).Decode(post); err != nil {
			ErrResponse(w, http.StatusBadRequest, errors.New("invalid group message"))
			return
		}
		fields := strings.Fields(post.Text)
		if len(fields) > 0 && fields[0] == "/link" {
			if !owner {
				ErrResponse(w, http.StatusForbidden, errors.New("only the group owner can link its room"))
			} else if len(fields) != 2 || !meetRoomRef.MatchString(fields[1]) {
				ErrResponse(w, http.StatusBadRequest, errors.New("use /link ROOM with the durable Meet room reference"))
			} else {
				linkMeetGroup(w, r, base, slot, fields[1])
			}
			return
		}
	}
	var link store.MeetRoomLink
	if err := store.DB.First(&link, "channel_id = ?", slot.Channel.ID).Error; err != nil {
		ErrResponse(w, http.StatusNotFound, errors.New("group has no linked room"))
		return
	}
	response, err := requestMeetGroup(r, base, link.Room, post)
	if err != nil {
		ErrResponse(w, http.StatusBadGateway, errors.New("Meet relay is unavailable"))
		return
	}
	defer response.Body.Close()
	// Membership might have changed while a device waited for its next page.
	if current, _, err := meetGroupMembership(mux.Vars(r)["group"], member); err != nil || current.Channel.ID != slot.Channel.ID {
		ErrResponse(w, http.StatusForbidden, errors.New("group unavailable to this member"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w, response.Body)
}

func meetGroupMembership(group, member string) (store.ChannelSlot, bool, error) {
	var identity store.SSOIdentity
	var account store.Account
	var slots []store.ChannelSlot
	if err := store.DB.Where("email = ?", member).First(&identity).Error; err != nil {
		return store.ChannelSlot{}, false, err
	}
	if err := store.DB.Where("disabled = ?", false).First(&account, identity.AccountID).Error; err != nil {
		return store.ChannelSlot{}, false, err
	}
	err := store.DB.Preload("Channel.Members.Card").Where("channel_slot_id = ? AND channel_id > 0", group).Limit(2).Find(&slots).Error
	if err != nil || len(slots) != 1 || slots[0].Channel == nil {
		return store.ChannelSlot{}, false, errors.New("group unavailable to this member")
	}
	slot := slots[0]
	if slot.AccountID == account.ID {
		return slot, true, nil
	}
	if !isMember(account.GUID, slot.Channel.Members) {
		return store.ChannelSlot{}, false, errors.New("group unavailable to this member")
	}
	return slot, false, nil
}

func linkMeetGroup(w http.ResponseWriter, r *http.Request, base *url.URL, slot store.ChannelSlot, room string) {
	response, err := requestMeetGroup(r, base, room, nil)
	if err != nil {
		ErrResponse(w, http.StatusBadGateway, errors.New("Meet relay is unavailable"))
		return
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		ErrResponse(w, response.StatusCode, errors.New("Meet room unavailable to this member"))
		return
	}
	link := store.MeetRoomLink{ChannelID: slot.ChannelID, Room: room}
	err = store.DB.Transaction(func(tx *gorm.DB) error {
		var active store.ChannelSlot
		if err := tx.First(&active, "id = ? AND account_id = ? AND channel_id = ?", slot.ID, slot.AccountID, slot.ChannelID).Error; err != nil {
			return err
		}
		var existing store.MeetRoomLink
		err := tx.First(&existing, "channel_id = ?", slot.ChannelID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tx.Create(&link).Error
		}
		if err != nil {
			return err
		}
		if existing.Room != room {
			return errors.New("group is already linked to another room")
		}
		return nil
	})
	if err != nil {
		ErrResponse(w, http.StatusConflict, errors.New("could not link group to that room"))
		return
	}
	WriteResponse(w, map[string]string{"room": room})
}

func requestMeetGroup(r *http.Request, base *url.URL, room string, post *meetGroupPost) (*http.Response, error) {
	target := base.JoinPath("api", "klatch", "rooms", room)
	method := http.MethodGet
	var body io.Reader
	if post != nil {
		method = http.MethodPost
		payload, err := json.Marshal(post)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(payload)
	} else if r.Method == http.MethodGet {
		query := r.URL.Query()
		target.RawQuery = url.Values{"after": {query.Get("after")}, "wait": {query.Get("wait")}}.Encode()
	}
	request, err := http.NewRequestWithContext(r.Context(), method, target.String(), body)
	if err != nil {
		return nil, err
	}
	for _, header := range []string{"Remote-User", "Remote-Groups", "X-Forwarded-Prefix", "X-Outpost-Identity-Ts", "X-Outpost-Identity-Sig"} {
		request.Header.Set(header, r.Header.Get(header))
	}
	if post != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return meetGroupClient.Do(request)
}
