package coolq

import (
	"reflect"
	"testing"

	"github.com/Ovler-Young/MiraiGo/message"

	"github.com/Ovler-Young/go-cqhttp/internal/msg"
	"github.com/Ovler-Young/go-cqhttp/pkg/onebot"
)

func TestMarketFaceToElements(t *testing.T) {
	face := &message.MarketFaceElement{
		Name:    "[谢谢老板]",
		FaceId:  []byte{0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89},
		TabId:   204524,
		SubType: 2,
	}
	got := toElements([]message.IMessageElement{face}, message.Source{SourceType: message.SourceGroup})
	want := []msg.Element{{
		Type: "mface",
		Data: []msg.Pair{
			{K: "emoji_id", V: "abcdef0123456789abcdef0123456789"},
			{K: "emoji_package_id", V: "204524"},
			{K: "sub_type", V: "2"},
			{K: "summary", V: "[谢谢老板]"},
			{K: "url", V: "https://gxh.vip.qq.com/club/item/parcel/item/ab/abcdef0123456789abcdef0123456789/raw300.gif"},
		},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestFriendImageToElementsSubType(t *testing.T) {
	img := &message.FriendImageElement{
		Md5:          []byte{0xab, 0xcd},
		Url:          "https://example.invalid/a",
		ImageBizType: message.CustomFaceImage,
	}
	got := toElements([]message.IMessageElement{img}, message.Source{SourceType: message.SourcePrivate})
	want := []msg.Element{{
		Type: "image",
		Data: []msg.Pair{
			{K: "file", V: "abcd.image"},
			{K: "subType", V: "1"},
			{K: "url", V: "https://example.invalid/a"},
		},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestSendImageSubType(t *testing.T) {
	tests := []struct {
		code string
		want message.ImageBizType
	}{
		{"[CQ:image,subType=1,file=base64://R0lGODlh]", message.CustomFaceImage},
		{"[CQ:image,subType=0,file=base64://R0lGODlh]", message.UnknownBizType},
		{"[CQ:image,file=base64://R0lGODlh]", message.UnknownBizType},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			elems := new(CQBot).ConvertStringMessage(onebot.V11, tt.code, message.SourcePrivate)
			if len(elems) != 1 {
				t.Fatalf("got %d elements, want 1", len(elems))
			}
			local, ok := elems[0].(*msg.LocalImage)
			if !ok {
				t.Fatalf("got %T, want a local image", elems[0])
			}
			group, private := new(message.GroupImageElement), new(message.FriendImageElement)
			copyImageOptions(group, local)
			copyImageOptions(private, local)
			if local.ImageBizType != tt.want || group.ImageBizType != tt.want || private.ImageBizType != tt.want {
				t.Errorf("biz type: local %d, group %d, private %d, want %d",
					local.ImageBizType, group.ImageBizType, private.ImageBizType, tt.want)
			}
		})
	}
}
