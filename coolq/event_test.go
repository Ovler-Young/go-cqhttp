package coolq

import (
	"encoding/hex"
	"os"
	"testing"

	"github.com/Ovler-Young/MiraiGo/message"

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

func TestHasNoPath(t *testing.T) {
	if !hasNoPath(quotedImageURL) {
		t.Errorf("hasNoPath(%q) = false, want true", quotedImageURL)
	}
	if hasNoPath(goodImageURL) {
		t.Errorf("hasNoPath(%q) = true, want false", goodImageURL)
	}
}
