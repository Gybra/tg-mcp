package main

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/makiuchi-d/gozxing"
	gozxingqr "github.com/makiuchi-d/gozxing/qrcode"
)

// Fictional login secrets: the tests check none of them ever leaves the login flow.
const (
	testPhone    = "+15550000001"
	testCode     = "24680"
	testPassword = "correct horse battery staple"
)

type loginRun struct {
	events  []LoginEvent
	answers []LoginAnswer
	asked   int
}

func (l *loginRun) out(e LoginEvent) { l.events = append(l.events, e) }

func (l *loginRun) answer() (LoginAnswer, error) {
	if l.asked >= len(l.answers) {
		return LoginAnswer{}, errors.New("no more answers")
	}
	l.asked++
	return l.answers[l.asked-1], nil
}

func (l *loginRun) kinds() string {
	var kinds []string
	for _, e := range l.events {
		kinds = append(kinds, e.Event)
	}
	return strings.Join(kinds, ",")
}

func (l *loginRun) assertNoSecrets(t *testing.T) {
	t.Helper()
	data, _ := json.Marshal(l.events)
	for _, secret := range []string{testPhone, strings.TrimPrefix(testPhone, "+"), testCode, testPassword} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("a login secret reached the output: %s", data)
		}
	}
}

var me = &tg.User{ID: selfID, AccessHash: 10, Self: true, FirstName: "Test", LastName: "User"}

func authorized() (*tg.AuthAuthorization, error) {
	return &tg.AuthAuthorization{User: me}, nil
}

// immediately makes every QR code expire at once.
func immediately(time.Duration) <-chan time.Time {
	c := make(chan time.Time, 1)
	c <- time.Now()
	return c
}

func never(time.Duration) <-chan time.Time { return nil }

func TestLoginQRRefresh(t *testing.T) {
	accepted := make(chan struct{}, 1)
	exports := 0
	steps := loginSteps{
		exportQR: func(context.Context) (qrlogin.Token, error) {
			exports++
			if exports == 2 {
				accepted <- struct{}{} // scanned while the second code is shown
			}
			return qrlogin.NewToken([]byte{byte(exports)}, int(time.Now().Add(30*time.Second).Unix())), nil
		},
		importQR:   func(context.Context) (*tg.AuthAuthorization, error) { return authorized() },
		qrAccepted: accepted,
		after: func(d time.Duration) <-chan time.Time {
			if exports == 1 {
				return immediately(d)
			}
			return never(d)
		},
	}
	run := &loginRun{}
	user, err := runLogin(ctx, steps, "qr", run.out, run.answer)
	if err != nil || user.ID != selfID {
		t.Fatalf("runLogin: %v", err)
	}
	if run.kinds() != "qr,qr,logged_in" || run.events[0].ExpiresIn < 25 || len(run.events[0].Modules) < 21 {
		t.Fatalf("events: %s %+v", run.kinds(), run.events[0].ExpiresIn)
	}
	if !strings.Contains(run.events[2].Message, "Test User") {
		t.Fatalf("logged in message: %q", run.events[2].Message)
	}
}

func TestLoginQRThen2FA(t *testing.T) {
	accepted := make(chan struct{}, 1)
	accepted <- struct{}{}
	var checked []string
	steps := loginSteps{
		exportQR: func(context.Context) (qrlogin.Token, error) {
			return qrlogin.NewToken([]byte{1}, int(time.Now().Unix())+30), nil
		},
		importQR: func(context.Context) (*tg.AuthAuthorization, error) {
			return nil, tgerr.New(401, "SESSION_PASSWORD_NEEDED")
		},
		qrAccepted:   accepted,
		after:        never,
		passwordHint: func(context.Context) (string, error) { return "the usual", nil },
		checkPassword: func(_ context.Context, password string) (*tg.AuthAuthorization, error) {
			checked = append(checked, password)
			if password != testPassword {
				return nil, auth.ErrPasswordInvalid
			}
			return authorized()
		},
	}
	run := &loginRun{answers: []LoginAnswer{{Password: "wrong"}, {Password: testPassword}}}
	if _, err := runLogin(ctx, steps, "qr", run.out, run.answer); err != nil {
		t.Fatalf("runLogin: %v", err)
	}
	if run.kinds() != "qr,need_password,notice,need_password,logged_in" || run.events[1].Hint != "the usual" || len(checked) != 2 {
		t.Fatalf("events: %s %+v", run.kinds(), run.events)
	}
	run.assertNoSecrets(t)
}

func phoneSteps(signIn func(code string) (*tg.AuthAuthorization, error)) loginSteps {
	return loginSteps{
		sendCode: func(_ context.Context, phone string) (tg.AuthSentCodeClass, error) {
			if phone != testPhone {
				return nil, tgerr.New(400, "PHONE_NUMBER_INVALID")
			}
			return &tg.AuthSentCode{Type: &tg.AuthSentCodeTypeApp{Length: 5}, PhoneCodeHash: "hash"}, nil
		},
		signIn: func(_ context.Context, phone, code, hash string) (*tg.AuthAuthorization, error) {
			if phone != testPhone || hash != "hash" {
				return nil, errors.New("wrong phone or hash")
			}
			return signIn(code)
		},
		passwordHint: func(context.Context) (string, error) { return "", nil },
		checkPassword: func(_ context.Context, password string) (*tg.AuthAuthorization, error) {
			if password != testPassword {
				return nil, auth.ErrPasswordInvalid
			}
			return authorized()
		},
		after: never,
	}
}

func TestLoginPhoneCode(t *testing.T) {
	steps := phoneSteps(func(code string) (*tg.AuthAuthorization, error) {
		if code != testCode {
			return nil, tgerr.New(400, "PHONE_CODE_INVALID")
		}
		return authorized()
	})
	run := &loginRun{answers: []LoginAnswer{{Phone: "+1 (555) 000-0001"}, {Code: "11111"}, {Code: testCode}}}
	if _, err := runLogin(ctx, steps, "phone", run.out, run.answer); err != nil {
		t.Fatalf("runLogin: %v", err)
	}
	// A phone number with spaces is normalized; a wrong code is asked again.
	if run.kinds() != "need_phone,code_sent,need_code,notice,need_code,logged_in" {
		t.Fatalf("events: %s", run.kinds())
	}
	if sent := run.events[1]; sent.CodeType != "app" || sent.CodeLength != 5 {
		t.Fatalf("code_sent: %+v", sent)
	}
	run.assertNoSecrets(t)
}

func TestLoginPhoneThen2FA(t *testing.T) {
	steps := phoneSteps(func(string) (*tg.AuthAuthorization, error) { return nil, auth.ErrPasswordAuthNeeded })
	run := &loginRun{answers: []LoginAnswer{{Phone: testPhone}, {Code: testCode}, {Password: testPassword}}}
	if _, err := runLogin(ctx, steps, "phone", run.out, run.answer); err != nil || run.kinds() != "need_phone,code_sent,need_code,need_password,logged_in" {
		t.Fatalf("runLogin: %v, %s", err, run.kinds())
	}
	run.assertNoSecrets(t)
}

func TestLoginGivesUp(t *testing.T) {
	cases := map[string]struct {
		signIn  func(string) (*tg.AuthAuthorization, error)
		answers []LoginAnswer
		want    string
	}{
		"wrong code three times": {
			func(string) (*tg.AuthAuthorization, error) { return nil, tgerr.New(400, "PHONE_CODE_INVALID") },
			[]LoginAnswer{{Phone: testPhone}, {Code: "1"}, {Code: "2"}, {Code: "3"}}, "code",
		},
		"expired code": {
			func(string) (*tg.AuthAuthorization, error) { return nil, tgerr.New(400, "PHONE_CODE_EXPIRED") },
			[]LoginAnswer{{Phone: testPhone}, {Code: testCode}}, "expired",
		},
		"no account": {
			func(string) (*tg.AuthAuthorization, error) { return nil, &auth.SignUpRequired{} },
			[]LoginAnswer{{Phone: testPhone}, {Code: testCode}}, "Telegram app",
		},
		"wrong password three times": {
			func(string) (*tg.AuthAuthorization, error) { return nil, auth.ErrPasswordAuthNeeded },
			[]LoginAnswer{{Phone: testPhone}, {Code: testCode}, {Password: "a"}, {Password: "b"}, {Password: "c"}}, "password",
		},
		"cancelled": {
			func(string) (*tg.AuthAuthorization, error) { return authorized() },
			[]LoginAnswer{{Phone: testPhone}, {Cancel: true}}, "cancelled",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			run := &loginRun{answers: c.answers}
			_, err := runLogin(ctx, phoneSteps(c.signIn), "phone", run.out, run.answer)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error about %q", err, c.want)
			}
			if run.asked != len(c.answers) {
				t.Fatalf("asked %d times, want %d", run.asked, len(c.answers))
			}
			run.assertNoSecrets(t)
		})
	}
}

func TestLoginCodeTypes(t *testing.T) {
	for want, typ := range map[string]tg.AuthSentCodeTypeClass{
		"app": &tg.AuthSentCodeTypeApp{Length: 5}, "sms": &tg.AuthSentCodeTypeSMS{Length: 5}, "call": &tg.AuthSentCodeTypeCall{Length: 5},
		"email": &tg.AuthSentCodeTypeEmailCode{Length: 6}, "other": &tg.AuthSentCodeTypeFlashCall{},
	} {
		if got, _ := describeCode(typ); got != want {
			t.Errorf("%T: %s, want %s", typ, got, want)
		}
	}
}

func TestQRDecodes(t *testing.T) {
	token := qrlogin.NewToken([]byte("fictional login token bytes, not a real one"), 0)
	modules, err := qrModules(token.URL())
	if err != nil {
		t.Fatal(err)
	}
	const scale = 4
	size := len(modules) * scale
	img := image.NewGray(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			c := color.Gray{Y: 255}
			if modules[y/scale][x/scale] == '1' {
				c.Y = 0
			}
			img.SetGray(x, y, c)
		}
	}
	bitmap, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		t.Fatal(err)
	}
	result, err := gozxingqr.NewQRCodeReader().Decode(bitmap, nil)
	if err != nil || result.GetText() != token.URL() || !strings.HasPrefix(token.URL(), "tg://login?token=") {
		t.Fatalf("decoded %v, %v", result, err)
	}
}

func TestLoginQRExpiredByClockSkew(t *testing.T) {
	// A computer clock ahead of Telegram's makes every code look expired: never refresh in a tight loop.
	var waits []time.Duration
	exports := 0
	accepted := make(chan struct{}, 1)
	steps := loginSteps{
		exportQR: func(context.Context) (qrlogin.Token, error) {
			exports++
			if exports == 3 {
				accepted <- struct{}{}
			}
			return qrlogin.NewToken([]byte{byte(exports)}, int(time.Now().Add(-time.Minute).Unix())), nil
		},
		importQR:   func(context.Context) (*tg.AuthAuthorization, error) { return authorized() },
		qrAccepted: accepted,
		after: func(d time.Duration) <-chan time.Time {
			waits = append(waits, d)
			if exports < 3 {
				return immediately(d)
			}
			return never(d)
		},
	}
	run := &loginRun{}
	if _, err := runLogin(ctx, steps, "qr", run.out, run.answer); err != nil {
		t.Fatal(err)
	}
	for _, w := range waits {
		if w < minQRWait {
			t.Fatalf("waited %v between QR codes, want at least %v", w, minQRWait)
		}
	}
}
