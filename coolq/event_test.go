package coolq

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/Ovler-Young/MiraiGo/message"
	"github.com/stretchr/testify/require"

	"github.com/Ovler-Young/go-cqhttp/internal/cache"
)

// URLs copied from a logged group message and from the failed conversion of
// the same image after someone quoted it.
const (
	goodImageURL   = "https://gchat.qpic.cn/download?appid=1407&fileid=EhScHtAP_KxEtziJmhhhlw-rN_STDhiiwCUg_woosImBzJ3emAMyBHByb2RQgL2jAVoQ6apqQrI5CDenth8aKwnEv3oCOzeCAQJuag&rkey=CAQSMFiKZ2EjS0YY-P5LhibswDMfoG1kjNFLKu4-hZxw0QamiKdvBjwmF9JHTVdfIpps7Q&spec=0"
	quotedImageURL = "https://gchat.qpic.cn&rkey=CAQSMFiKZ2EjS0YY-P5LhibswDMfoG1kjNFLKu4-hZxw0QamiKdvBjwmF9JHTVdfIpps7Q&spec=0"
)

func TestCheckMediaKeepsCachedURLForQuotedImage(t *testing.T) {
	dir := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err = os.MkdirAll("data", 0o755); err != nil {
		t.Fatal(err)
	}
	cache.Init()

	md5, _ := hex.DecodeString("0f4fc887ecfd027d52214911f7f2d77d")
	bot := &CQBot{}
	bot.checkMedia([]message.IMessageElement{&message.GroupImageElement{Md5: md5, Size: 1, Url: goodImageURL}}, 1)

	// the parser turns the pathless URL into the md5 fallback URL
	fallbackURL := "https://gchat.qpic.cn/gchatpic_new/0/0-0-0F4FC887ECFD027D52214911F7F2D77D/0?term=2"
	for _, u := range []string{quotedImageURL, fallbackURL} {
		quoted := &message.GroupImageElement{Md5: md5, Size: 1, Url: u}
		bot.checkMedia([]message.IMessageElement{quoted}, 1)
		if quoted.Url != goodImageURL {
			t.Fatalf("quoted image URL = %q, want the cached %q", quoted.Url, goodImageURL)
		}
	}
	if got := cachedImageURL(md5); got != goodImageURL {
		t.Fatalf("cached URL = %q, want %q", got, goodImageURL)
	}
}

func TestLacksAddress(t *testing.T) {
	for u, want := range map[string]bool{
		goodImageURL: false,
		// pushed and forwarded pictures without an address, and the same picture from history
		"https://gchat.qpic.cn/gchatpic_new/0/0-0-8FF0CEAC5556C6A5884FA726DEBF2B8D/0?term=2":                                      true,
		"https://gchat.qpic.cn/gchatpic_new/450185728/737082230-2179200003-D48C68E301834C7CD9CB4D892431846C/0?term=2&is_origin=1": true,
		// uploaded from here
		"https://gchat.qpic.cn/gchatpic_new/1/0-0-8FF0CEAC5556C6A5884FA726DEBF2B8D/0?term=2": false,
	} {
		if got := lacksAddress(u); got != want {
			t.Errorf("lacksAddress(%q) = %v, want %v", u, got, want)
		}
	}
}

func TestCheckMediaNotesTheGroupOfAForward(t *testing.T) {
	const group, friend = 710343465, 10002
	bot := &CQBot{Client: &client.QQClient{GroupList: []*client.GroupInfo{{Code: group}}}}
	bot.checkMedia([]message.IMessageElement{&message.ForwardElement{ResId: "in a group"}}, group)
	bot.checkMedia([]message.IMessageElement{&message.ForwardElement{ResId: "in private"}}, friend)
	got, _ := bot.forwardGroups.Load("in a group")
	require.EqualValues(t, group, got)
	_, ok := bot.forwardGroups.Load("in private")
	require.False(t, ok)
}

func TestOfflineFileEventNamesSenderAndRecipient(t *testing.T) {
	const self, friend = 10001, 10002
	var got []byte
	bot := &CQBot{Client: &client.QQClient{Uin: self, FriendList: []*client.FriendInfo{{Uin: friend}}}}
	bot.OnEventPush(func(e *Event) { got = append([]byte(nil), e.JSONBytes()...) })

	for _, c := range []struct {
		name           string
		sender, target int64
	}{
		{"sent by the account itself", self, friend},
		{"sent by a friend", friend, self},
	} {
		t.Run(c.name, func(t *testing.T) {
			got = nil
			bot.offlineFileEvent(bot.Client, &client.OfflineFileEvent{
				FileName: "a.txt", FileSize: 3, DownloadUrl: "http://example.com/a", Sender: c.sender, Target: c.target,
			})
			var ev struct {
				NoticeType string `json:"notice_type"`
				UserID     int64  `json:"user_id"`
				TargetID   int64  `json:"target_id"`
				File       struct {
					Name string
					Size int64
					URL  string
				}
			}
			require.NoError(t, json.Unmarshal(got, &ev))
			require.Equal(t, "offline_file", ev.NoticeType)
			require.Equal(t, c.sender, ev.UserID)
			require.Equal(t, c.target, ev.TargetID)
			require.Equal(t, "a.txt", ev.File.Name)
			require.Equal(t, int64(3), ev.File.Size)
			require.Equal(t, "http://example.com/a", ev.File.URL)
		})
	}
}
