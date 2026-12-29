package coolq_test

import (
	"fmt"
	"net"
	"reflect"
	"testing"

	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/Ovler-Young/MiraiGo/message"
	"github.com/stretchr/testify/require"

	"github.com/Ovler-Young/go-cqhttp/db"
	"github.com/Ovler-Young/go-cqhttp/global"
)

// answerHistory connects cli to a stand-in for the QQ server, where each history
// request gets ms. A client reads from the connection only after a login, so the
// answer is handed to the waiting request.
func answerHistory(t *testing.T, cli *client.QQClient, ms []*message.GroupMessage) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	require.NoError(t, cli.TCP.Connect(l.Addr().String()))
	conn, err := l.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	unexported := func(ptr reflect.Value, name string) reflect.Value {
		f := ptr.Elem().FieldByName(name)
		return reflect.NewAt(f.Type(), f.Addr().UnsafePointer())
	}
	waiting := unexported(reflect.ValueOf(cli), "handlers").MethodByName("Range")
	answer := reflect.MakeFunc(waiting.Type().In(0), func(args []reflect.Value) []reflect.Value {
		(*unexported(args[1], "fun").Interface().(*func(any, error)))(ms, nil)
		return []reflect.Value{reflect.ValueOf(true)}
	})
	go func() {
		for buf := make([]byte, 4096); ; {
			if _, err := conn.Read(buf); err != nil {
				return
			}
			waiting.Call([]reflect.Value{answer})
		}
	}()
}

func TestGroupHistoryKeepsReplyID(t *testing.T) {
	const group = 5
	for _, seq := range []int32{1000, 70000} {
		t.Run(fmt.Sprint(seq), func(t *testing.T) {
			start, _, _ := catchupStart(t)
			bot := start()
			bot.Start()
			bot.Client.GroupList = []*client.GroupInfo{{Code: group, Members: []*client.GroupMemberInfo{{Uin: catchupFriend}}}}
			quoted := &message.GroupMessage{
				Id: seq, GroupCode: group, Sender: &message.Sender{Uin: catchupFriend},
				Elements: []message.IMessageElement{message.NewText("question")},
			}
			reply := &message.GroupMessage{
				Id: seq + 1, GroupCode: group, Sender: &message.Sender{Uin: catchupFriend},
				Elements: []message.IMessageElement{message.NewReply(quoted), message.NewText("answer")},
			}
			stored := func() any {
				return bot.CQGetMessage(db.ToGlobalID(group, seq+1))["data"].(global.MSG)["message"]
			}

			bot.PushGroup(quoted)
			bot.PushGroup(reply)
			want := fmt.Sprintf("[CQ:reply,id=%d]answer", db.ToGlobalID(group, seq))
			require.Equal(t, want, stored())

			answerHistory(t, bot.Client, []*message.GroupMessage{reply})
			require.Equal(t, "ok", bot.CQGetGroupMessageHistory(group, int64(seq+1))["status"])
			require.Equal(t, want, stored())
		})
	}
}
