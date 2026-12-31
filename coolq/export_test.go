package coolq

import (
	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/Ovler-Young/MiraiGo/message"

	"github.com/Ovler-Young/go-cqhttp/global"
)

// DispatchEvent lets external tests send an event to the reporters.
func (bot *CQBot) DispatchEvent(typ string, others global.MSG) { bot.dispatchEvent(typ, others) }

// Reporters returns how many reporters are registered.
func (bot *CQBot) Reporters() int {
	bot.lock.RLock()
	defer bot.lock.RUnlock()
	return len(bot.events)
}

// Holding tells external tests whether private messages are held back.
func (bot *CQBot) Holding() bool {
	bot.held.mu.Lock()
	defer bot.held.mu.Unlock()
	return bot.held.holds > 0
}

// PushPrivate, PushGroup and HandOver let external tests act as the QQ server.
func (bot *CQBot) PushPrivate(m *message.PrivateMessage) { bot.privateMessageEvent(bot.Client, m) }
func (bot *CQBot) PushGroup(m *message.GroupMessage)     { bot.groupMessageEvent(bot.Client, m) }

// HandOver passes on a message of a login answer.
func (bot *CQBot) HandOver(m *client.OfflinePrivateMessage) {
	bot.offlinePrivateMessageEvent(bot.Client, m)
}

// PushTemp acts as the QQ server with a temporary session message.
func (bot *CQBot) PushTemp(e *client.TempMessageEvent) { bot.tempMessageEvent(bot.Client, e) }

// TempGroup returns the group a user who is not a friend is answered through.
func (bot *CQBot) TempGroup(user int64) int64 { return bot.tempGroup(user) }
