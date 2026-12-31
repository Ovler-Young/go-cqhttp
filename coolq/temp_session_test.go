package coolq_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/Ovler-Young/MiraiGo/message"
	"github.com/stretchr/testify/require"

	"github.com/Ovler-Young/go-cqhttp/coolq"
	"github.com/Ovler-Young/go-cqhttp/db"
	"github.com/Ovler-Young/go-cqhttp/global"
	"github.com/Ovler-Young/go-cqhttp/internal/base"
)

func TestTemporarySession(t *testing.T) {
	const stranger = 10003
	start, run, expect := catchupStart(t)
	base.AllowTempSession = true
	t.Cleanup(func() { base.AllowTempSession = false })
	stop := time.Now().Unix() - 100

	groups := func(bot *coolq.CQBot) {
		member := []*client.GroupMemberInfo{{Uin: stranger, Nickname: "stranger"}, {Uin: stranger + 1}, {Uin: stranger + 2}}
		bot.Client.GroupList = []*client.GroupInfo{{Code: 5, Members: member}, {Code: 6, Members: member}}
	}
	received := func(id int32, sent int64) *client.TempMessageEvent {
		return &client.TempMessageEvent{
			Message: &message.TempMessage{
				Id: id, InternalId: id * 10, Time: int32(sent), Self: catchupSelf,
				Sender:   &message.Sender{Uin: stranger},
				Elements: []message.IMessageElement{message.NewText(fmt.Sprintf("text%d", id))},
			},
			Session: &client.TempSessionInfo{Source: client.GroupSource, GroupCode: 6, Sender: stranger},
		}
	}

	bot := start()
	run(bot)
	groups(bot)
	bot.PushTemp(received(1, stop))
	expect("message text1 now")
	stored := bot.CQGetMessage(db.ToGlobalID(stranger, 1))
	require.Equal(t, "ok", stored["status"])

	// restarted: the login answer has the message again, and one that waited
	bot = start()
	bot.PushTemp(received(1, stop))
	bot.PushTemp(received(2, stop+20))
	groups(bot)
	run(bot)
	expect(fmt.Sprint("message text2 ", stop+20))

	// restarted again: no session in memory, the reply goes by what is stored
	bot = start()
	bot.Start() // before there are groups, so that no history of theirs is asked for
	groups(bot)
	require.EqualValues(t, 6, bot.TempGroup(stranger), "the group of the session, not the first in common")
	require.EqualValues(t, 0, bot.TempGroup(stranger+1), "no session, though there are groups in common")
	require.EqualValues(t, -1, bot.SendPrivateMessage(stranger+1, 0, &message.SendingMessage{
		Elements: []message.IMessageElement{message.NewText("yes")},
	}))
	unknown := received(4, time.Now().Unix()) // a session whose group is not known
	unknown.Message.Sender.Uin, unknown.Session.Sender, unknown.Session.GroupCode = stranger+2, stranger+2, 0
	bot.PushTemp(unknown)
	require.EqualValues(t, 5, bot.TempGroup(stranger+2))

	send := func() int32 {
		return bot.SendPrivateMessage(stranger, 0, &message.SendingMessage{Elements: []message.IMessageElement{message.NewText("yes")}})
	}
	answerRequests(t, bot.Client, []byte{}) // QQ accepts: result 0
	id := send()
	require.NotEqualValues(t, -1, id)
	require.Equal(t, "private", bot.CQGetMessage(id)["data"].(global.MSG)["message_type"])
	sent, err := db.GetPrivateMessageByGlobalID(id)
	require.NoError(t, err)
	answerRequests(t, bot.Client, []byte{0x08, 0x10}) // result 16
	require.EqualValues(t, -1, send())

	// the next login has the server's copy of it, and one sent from another device
	bot = start()
	own := func(seq, random int32, at int64) *message.PrivateMessage {
		m := catchupMessage(catchupSelf, seq, random, at)
		m.Target = stranger
		return m
	}
	now := time.Now().Unix()
	bot.HandOver(handedOver(own(sent.Attribute.MessageSeq, sent.Attribute.InternalID, now+3)))
	bot.HandOver(handedOver(own(3, 33, now)))
	run(bot)
	expect(fmt.Sprint("message_sent text33 ", "now"))
}
