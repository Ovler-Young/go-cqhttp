package gocq

import (
	"bytes"
	"errors"
	"image"
	"image/png"
	"os"
	"testing"
	"time"

	"github.com/Ovler-Young/MiraiGo/client"
	"github.com/stretchr/testify/require"
)

func TestWaitForScan(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	cli = new(client.QQClient)
	t.Cleanup(func() {
		cli = nil
		require.NoError(t, os.Chdir(wd))
	})

	const noAnswer client.QRCodeLoginState = -1
	timedOut := errors.New("Packet timed out")
	login := new(client.QRCodeLoginInfo)
	// The answers to the queries for each code, nil if it cannot be fetched.
	codes := [][]client.QRCodeLoginState{
		nil,
		{client.QRCodeWaitingForScan, client.QRCodeWaitingForScan, client.QRCodeTimeout},
		{client.QRCodeWaitingForScan, client.QRCodeWaitingForConfirm, client.QRCodeCanceled},
		{client.QRCodeWaitingForScan, noAnswer},
		nil,
		{client.QRCodeTimeout},
		{client.QRCodeWaitingForScan, client.QRCodeWaitingForConfirm, client.QRCodeConfirmed},
	}
	code := -1
	fetch := func() (*client.QRCodeLoginResponse, error) {
		code++
		if codes[code] == nil {
			return nil, timedOut
		}
		var img bytes.Buffer
		require.NoError(t, png.Encode(&img, image.NewGray(image.Rect(0, 0, code, code))))
		return &client.QRCodeLoginResponse{State: client.QRCodeImageFetch, ImageData: img.Bytes(), Sig: []byte{byte(code)}}, nil
	}
	query := func(sig []byte) (*client.QRCodeLoginResponse, error) {
		require.Equal(t, []byte{byte(code)}, sig)
		file, err := os.ReadFile("qrcode.png")
		require.NoError(t, err)
		shown, err := png.DecodeConfig(bytes.NewReader(file))
		require.NoError(t, err)
		require.Equal(t, code, shown.Width, "qrcode.png is not the code that is asked about")

		require.NotEmpty(t, codes[code], "asked again about a dead code")
		state := codes[code][0]
		codes[code] = codes[code][1:]
		if state == noAnswer {
			return nil, timedOut
		}
		return &client.QRCodeLoginResponse{State: state, LoginInfo: login}, nil
	}
	pauses := 0
	sleep := func(d time.Duration) {
		if d == qrcodeRetryDelay {
			pauses++
			require.NoFileExists(t, "qrcode.png", "a dead code is still shown")
		}
	}

	require.Same(t, login, waitForScan(fetch, query, sleep))
	require.Equal(t, len(codes)-1, code)
	require.Equal(t, len(codes)-1, pauses, "every failed code is followed by one pause")
	require.NoFileExists(t, "qrcode.png")
}
