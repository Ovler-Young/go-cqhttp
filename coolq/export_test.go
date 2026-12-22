package coolq

import "github.com/Ovler-Young/go-cqhttp/global"

// DispatchEvent lets external tests send an event to the reporters.
func (bot *CQBot) DispatchEvent(typ string, others global.MSG) { bot.dispatchEvent(typ, others) }

// Reporters returns how many reporters are registered.
func (bot *CQBot) Reporters() int {
	bot.lock.RLock()
	defer bot.lock.RUnlock()
	return len(bot.events)
}
