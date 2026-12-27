package coolq_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/Ovler-Young/MiraiGo/message"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gopkg.in/yaml.v3"

	"github.com/Ovler-Young/go-cqhttp/coolq"
	"github.com/Ovler-Young/go-cqhttp/db"
	_ "github.com/Ovler-Young/go-cqhttp/db/leveldb"
	"github.com/Ovler-Young/go-cqhttp/internal/base"
	"github.com/Ovler-Young/go-cqhttp/modules/servers"
)

const (
	catchupSelf   = 10001
	catchupFriend = 10002
)

// catchupStart returns what starts a client with an empty store that posts its
// events to a local server. expect checks the next private events, each as type,
// text and time: they leave the client in this order, and each is posted once.
func catchupStart(t *testing.T) (start func() *coolq.CQBot, run func(*coolq.CQBot), expect func(want ...string)) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	t.Cleanup(func() { _ = os.Chdir(wd) })
	config := func(text string) (conf map[string]yaml.Node) {
		require.NoError(t, yaml.Unmarshal([]byte(text), &conf))
		return
	}
	base.Database = config("leveldb: {enable: true}")
	db.Init()
	require.NoError(t, db.Open())
	base.PostFormat, base.ReportSelfMessage = "string", true
	t.Cleanup(func() { base.PostFormat, base.ReportSelfMessage = "", false })

	events, posts := make(chan string, 100), make(chan string, 100)
	note := func(ch chan string, body []byte) {
		ev := gjson.ParseBytes(body)
		if ev.Get("message_type").Str != "private" {
			return
		}
		sent := ev.Get("time").String()
		if time.Since(time.Unix(ev.Get("time").Int(), 0)).Abs() < 5*time.Second {
			sent = "now"
		}
		ch <- fmt.Sprint(ev.Get("post_type"), " ", ev.Get("raw_message"), " ", sent)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		note(posts, body)
	}))
	t.Cleanup(srv.Close)
	start = func() *coolq.CQBot {
		cli := client.NewClientEmpty()
		cli.UseDevice(client.GenRandomDevice())
		cli.Uin = catchupSelf
		return coolq.NewQQBot(cli)
	}
	run = func(bot *coolq.CQBot) {
		bot.HoldPrivateMessages() // until both reporters are there
		bot.Start()
		base.Servers = []map[string]yaml.Node{config(fmt.Sprintf("http: {post: [{url: '%s'}]}", srv.URL))}
		servers.Run(bot)
		require.Eventually(t, func() bool { return bot.Reporters() == 1 }, 5*time.Second, time.Millisecond)
		bot.OnEventPush(func(e *coolq.Event) { note(events, e.JSONBytes()) })
		bot.ReleasePrivateMessages()
	}
	expect = func(want ...string) {
		var posted []string
		for _, w := range want {
			require.Equal(t, w, receive(t, events))
			posted = append(posted, receive(t, posts))
		}
		require.ElementsMatch(t, want, posted)
		require.Never(t, func() bool { return len(events)+len(posts) > 0 }, 50*time.Millisecond, 10*time.Millisecond)
	}
	return start, run, expect
}

func catchupMessage(sender int64, id, random int32, sent int64) *message.PrivateMessage {
	target := int64(catchupSelf)
	if sender == catchupSelf {
		target = catchupFriend
	}
	return &message.PrivateMessage{
		Id: id, InternalId: random, Self: catchupSelf, Target: target, Time: int32(sent),
		Sender:   &message.Sender{Uin: sender, Nickname: "name"},
		Elements: []message.IMessageElement{message.NewText(fmt.Sprintf("text%d", random))},
	}
}

func handedOver(m *message.PrivateMessage) *client.OfflinePrivateMessage {
	return &client.OfflinePrivateMessage{
		Sender: m.Sender.Uin, Target: m.Target, Id: m.Id, InternalId: m.InternalId, Time: m.Time,
		Parse: func() *message.PrivateMessage { return m },
	}
}

func TestPrivateMessagesDuringRestart(t *testing.T) {
	start, run, expect := catchupStart(t)
	stop := time.Now().Unix() - 100

	bot := start()
	run(bot)
	known := catchupMessage(catchupFriend, 1, 1, stop-20)
	bot.PushPrivate(known)
	fromPhone := catchupMessage(catchupSelf, 22912, 2, stop-10)
	bot.PushPrivate(fromPhone)
	expect("message text1 now", "message_sent text2 now")
	bot.Client.GroupList = []*client.GroupInfo{{Code: 5, Members: []*client.GroupMemberInfo{{Uin: catchupFriend}}}}
	bot.PushGroup(&message.GroupMessage{Id: 1, GroupCode: 5, Time: int32(stop), Sender: &message.Sender{Uin: catchupFriend}})
	sent := catchupMessage(catchupSelf, 22911, 3, stop+1)
	bot.InsertPrivateMessage(sent, message.Source{SourceType: message.SourcePrivate, PrimaryID: catchupFriend})

	logs := test.NewGlobal()
	bot = start()
	sentAtServer := *sent
	sentAtServer.Time += 3
	bot.HandOver(handedOver(catchupMessage(catchupFriend, 5, 13, stop+20)))
	bot.HandOver(handedOver(catchupMessage(catchupFriend, 4, 12, stop+20)))
	bot.HandOver(handedOver(catchupMessage(catchupSelf, 22911, 11, stop+2))) // from the phone, same number as sent
	bot.HandOver(handedOver(known))
	bot.HandOver(handedOver(fromPhone))
	bot.HandOver(handedOver(&sentAtServer))
	bot.HandOver(handedOver(catchupMessage(catchupFriend, 7, 999, stop-1)))
	bot.PushPrivate(catchupMessage(catchupFriend, 6, 14, stop+30))
	run(bot)
	expect(
		fmt.Sprint("message_sent text11 ", stop+2),
		fmt.Sprint("message text12 ", stop+20),
		fmt.Sprint("message text13 ", stop+20),
		fmt.Sprint("message text14 ", stop+30),
	)
	bot.PushPrivate(catchupMessage(catchupFriend, 8, 15, stop+40))
	expect("message text15 now")

	var skipped []string
	for _, entry := range logs.AllEntries() {
		require.NotContains(t, entry.Message, "text999")
		if strings.Contains(entry.Message, "未上报") {
			skipped = append(skipped, entry.Message)
		}
	}
	require.Equal(t, []string{
		"未上报较早的私聊消息: 发送者 10002, 序号 7, 时间 " + time.Unix(stop-1, 0).Format(time.DateTime),
		"登录时收到 1 条早于上次在线时间且没有记录的私聊消息, 未上报",
	}, skipped)
}

func TestPrivateMessagesDuringLostConnection(t *testing.T) {
	start, run, expect := catchupStart(t)
	bot := start()
	run(bot)
	lost := time.Now().Unix() + 100
	last := catchupMessage(catchupFriend, 1, 1, lost)
	bot.PushPrivate(last)
	expect("message text1 now")

	bot.HoldPrivateMessages()
	bot.PushPrivate(catchupMessage(catchupFriend, 4, 4, lost+30))
	bot.HandOver(handedOver(catchupMessage(catchupFriend, 2, 2, lost+10)))
	bot.HandOver(handedOver(catchupMessage(catchupFriend, 9, 9, lost-1)))
	bot.HandOver(handedOver(last))
	expect() // nothing yet
	bot.ReleasePrivateMessages()
	expect(fmt.Sprint("message text2 ", lost+10), fmt.Sprint("message text4 ", lost+30))
	bot.HandOver(handedOver(catchupMessage(catchupFriend, 3, 3, lost+20))) // a late part of the answer
	bot.HandOver(handedOver(catchupMessage(catchupFriend, 8, 8, lost-1)))
	expect(fmt.Sprint("message text3 ", lost+20))
}
