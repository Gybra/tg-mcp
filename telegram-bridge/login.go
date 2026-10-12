package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// Logging in creates a new Telegram session for this computer, listed in the
// Telegram apps under Settings › Devices. With --json, events are printed as
// JSON lines and answers are read as JSON lines from standard input, so the Pi
// extension can show them; phone numbers, codes and passwords never appear in
// events, logs, command arguments or files.

// LoginEvent is one step of the login.
type LoginEvent struct {
	Event      string   `json:"event"`                 // qr, need_phone, code_sent, need_code, need_password, notice, logged_in
	Modules    []string `json:"modules,omitempty"`     // QR rows, "1" = dark module, quiet zone included
	ExpiresIn  int      `json:"expires_in,omitempty"`  // seconds until the QR code is replaced
	CodeType   string   `json:"code_type,omitempty"`   // where the code was sent: app, sms, call, email or other
	CodeLength int      `json:"code_length,omitempty"` // expected number of characters, when known
	Hint       string   `json:"hint,omitempty"`        // the user's own 2FA password hint
	Message    string   `json:"message,omitempty"`
}

// LoginAnswer answers need_phone, need_code or need_password.
type LoginAnswer struct {
	Phone    string `json:"phone,omitempty"`
	Code     string `json:"code,omitempty"`
	Password string `json:"password,omitempty"`
	Cancel   bool   `json:"cancel,omitempty"`
}

// loginSteps are the Telegram calls a login needs, replaced in tests.
type loginSteps struct {
	exportQR      func(ctx context.Context) (qrlogin.Token, error)
	importQR      func(ctx context.Context) (*tg.AuthAuthorization, error)
	qrAccepted    <-chan struct{}
	sendCode      func(ctx context.Context, phone string) (tg.AuthSentCodeClass, error)
	signIn        func(ctx context.Context, phone, code, hash string) (*tg.AuthAuthorization, error)
	passwordHint  func(ctx context.Context) (string, error)
	checkPassword func(ctx context.Context, password string) (*tg.AuthAuthorization, error)
	after         func(time.Duration) <-chan time.Time
}

const (
	maxLoginAttempts = 3
	minQRWait        = 5 * time.Second
)

var (
	errAlreadyLoggedIn = errors.New("this computer is already logged in to Telegram; to use another account, log out first with telegram-mcp logout")
	phoneSeparators    = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "")
	normalizedPhone    = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	loginCodePattern   = regexp.MustCompile(`^[0-9A-Za-z-]{1,20}$`)
)

// runLogin logs in with a QR code or a phone number and code, then the 2FA password if the account has one.
func runLogin(ctx context.Context, s loginSteps, method string, out func(LoginEvent), answer func() (LoginAnswer, error)) (*tg.User, error) {
	var authorization *tg.AuthAuthorization
	var err error
	if method == "phone" {
		authorization, err = loginWithPhone(ctx, s, out, answer)
	} else {
		authorization, err = loginWithQR(ctx, s, out)
	}
	if isPasswordNeeded(err) {
		authorization, err = loginPassword(ctx, s, out, answer)
	}
	if err != nil {
		return nil, err
	}
	user, ok := authorization.User.(*tg.User)
	if !ok {
		return nil, errors.New("Telegram did not return the account")
	}
	out(LoginEvent{Event: "logged_in", Message: "Logged in to Telegram as " + strings.TrimSpace(user.FirstName+" "+user.LastName) + "."})
	return user, nil
}

func isPasswordNeeded(err error) bool {
	return errors.Is(err, auth.ErrPasswordAuthNeeded) || tgerr.Is(err, "SESSION_PASSWORD_NEEDED")
}

// loginWithQR shows QR codes, replacing each one when it expires, until the phone accepts one.
func loginWithQR(ctx context.Context, s loginSteps, out func(LoginEvent)) (*tg.AuthAuthorization, error) {
	for {
		token, err := s.exportQR(ctx)
		var migrate *qrlogin.MigrationNeededError
		if errors.As(err, &migrate) || (err == nil && token.Empty()) {
			return s.importQR(ctx) // already accepted
		}
		if err != nil {
			return nil, loginError(err)
		}
		modules, err := qrModules(token.URL())
		if err != nil {
			return nil, err
		}
		// A computer clock ahead of Telegram's makes a fresh code look expired; never refresh in a tight loop.
		valid := max(time.Until(token.Expires()), minQRWait)
		out(LoginEvent{Event: "qr", Modules: modules, ExpiresIn: max(int(valid.Seconds()), 1)})
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.qrAccepted:
			return s.importQR(ctx)
		case <-s.after(valid):
		}
	}
}

func loginWithPhone(ctx context.Context, s loginSteps, out func(LoginEvent), answer func() (LoginAnswer, error)) (*tg.AuthAuthorization, error) {
	phone, sent, err := askPhone(ctx, s, out, answer)
	if err != nil {
		return nil, err
	}
	if success, ok := sent.(*tg.AuthSentCodeSuccess); ok {
		if a, ok := success.Authorization.(*tg.AuthAuthorization); ok {
			return a, nil
		}
		return nil, errors.New("Telegram asked for a step this login does not support")
	}
	code, ok := sent.(*tg.AuthSentCode)
	if !ok {
		return nil, errors.New("Telegram asked for a step this login does not support")
	}
	codeType, length := describeCode(code.Type)
	out(LoginEvent{Event: "code_sent", CodeType: codeType, CodeLength: length})
	for attempt := 1; ; attempt++ {
		out(LoginEvent{Event: "need_code"})
		a, err := nextAnswer(answer)
		if err != nil {
			return nil, err
		}
		if !loginCodePattern.MatchString(a.Code) {
			if attempt == maxLoginAttempts {
				return nil, errors.New("no valid code entered; start again to get a new code")
			}
			out(LoginEvent{Event: "notice", Message: "Enter the code Telegram sent you."})
			continue
		}
		authorization, err := s.signIn(ctx, phone, a.Code, code.PhoneCodeHash)
		var signUp *auth.SignUpRequired
		switch {
		case err == nil, isPasswordNeeded(err):
			return authorization, err
		case errors.As(err, &signUp):
			return nil, errors.New("this phone number has no Telegram account; create the account in the Telegram app first")
		case tgerr.Is(err, "PHONE_CODE_EXPIRED"):
			return nil, errors.New("the code expired; start again to get a new one")
		case tgerr.Is(err, "PHONE_CODE_INVALID", "PHONE_CODE_EMPTY") && attempt < maxLoginAttempts:
			out(LoginEvent{Event: "notice", Message: "Wrong code. Check the latest code Telegram sent you and try again."})
		case tgerr.Is(err, "PHONE_CODE_INVALID", "PHONE_CODE_EMPTY"):
			return nil, errors.New("the code was wrong three times; start again to get a new code")
		default:
			return nil, loginError(err)
		}
	}
}

// askPhone asks for the phone number until Telegram accepts it and sends a code.
func askPhone(ctx context.Context, s loginSteps, out func(LoginEvent), answer func() (LoginAnswer, error)) (string, tg.AuthSentCodeClass, error) {
	for attempt := 1; ; attempt++ {
		out(LoginEvent{Event: "need_phone"})
		a, err := nextAnswer(answer)
		if err != nil {
			return "", nil, err
		}
		phone := phoneSeparators.Replace(strings.TrimSpace(a.Phone))
		var notice string
		if normalizedPhone.MatchString(phone) {
			sent, err := s.sendCode(ctx, phone)
			switch {
			case err == nil:
				return phone, sent, nil
			case tgerr.Is(err, "PHONE_NUMBER_INVALID"):
				notice = "Telegram does not accept this phone number. Check the country code and try again."
			case tgerr.Is(err, "PHONE_NUMBER_BANNED"):
				return "", nil, errors.New("Telegram has banned this phone number")
			default:
				return "", nil, loginError(err)
			}
		} else {
			notice = "That is not a phone number with its country code. Example: +39 333 123 4567."
		}
		if attempt == maxLoginAttempts {
			return "", nil, errors.New("no valid phone number entered")
		}
		out(LoginEvent{Event: "notice", Message: notice})
	}
}

func loginPassword(ctx context.Context, s loginSteps, out func(LoginEvent), answer func() (LoginAnswer, error)) (*tg.AuthAuthorization, error) {
	hint, _ := s.passwordHint(ctx) // the hint only helps; logging in works without it
	for attempt := 1; ; attempt++ {
		out(LoginEvent{Event: "need_password", Hint: hint, Message: "This account has two-step verification. Enter its password."})
		a, err := nextAnswer(answer)
		if err != nil {
			return nil, err
		}
		if a.Password == "" || len(a.Password) > 256 {
			return nil, errors.New("no password entered")
		}
		authorization, err := s.checkPassword(ctx, a.Password)
		switch {
		case err == nil:
			return authorization, nil
		case !errors.Is(err, auth.ErrPasswordInvalid):
			return nil, loginError(err)
		case attempt == maxLoginAttempts:
			return nil, errors.New("the password was wrong three times")
		}
		out(LoginEvent{Event: "notice", Message: "Wrong password. Try again."})
	}
}

func nextAnswer(answer func() (LoginAnswer, error)) (LoginAnswer, error) {
	a, err := answer()
	if err != nil {
		return LoginAnswer{}, err
	}
	if a.Cancel {
		return LoginAnswer{}, errCancelled
	}
	return a, nil
}

// loginError keeps Telegram's error code, which helps, and drops anything else, which could hold a secret.
func loginError(err error) error {
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return fmt.Errorf("Telegram asks to wait %s before trying to log in again", wait.Round(time.Second))
	}
	if rpc, ok := tgerr.As(err); ok {
		return fmt.Errorf("Telegram refused the login (%s)", rpc.Type)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errors.New("the login failed; check the internet connection and try again")
}

// describeCode says where Telegram sent the login code.
func describeCode(t tg.AuthSentCodeTypeClass) (string, int) {
	switch t := t.(type) {
	case *tg.AuthSentCodeTypeApp:
		return "app", t.Length
	case *tg.AuthSentCodeTypeSMS:
		return "sms", t.Length
	case *tg.AuthSentCodeTypeSMSWord, *tg.AuthSentCodeTypeSMSPhrase:
		return "sms", 0
	case *tg.AuthSentCodeTypeCall:
		return "call", t.Length
	case *tg.AuthSentCodeTypeEmailCode:
		return "email", t.Length
	}
	return "other", 0
}

func deviceConfig() telegram.DeviceConfig {
	return telegram.DeviceConfig{DeviceModel: "telegram-mcp", SystemVersion: runtime.GOOS, AppVersion: version}
}

// loginAccount logs this computer in as a new Telegram session. It holds the
// API port, so no bridge runs meanwhile, and writes the session only after the
// login succeeded; a failed login leaves any previous session file untouched.
func loginAccount(ctx context.Context, dataDir, method string, out func(LoginEvent), answer func() (LoginAnswer, error), logger *slog.Logger) error {
	app, err := LoadAppConfig(dataDir)
	if err != nil {
		return err
	}
	listener, err := ListenLoopback(app.Address())
	if err != nil {
		return errors.New("the bridge is running; stop it first with telegram-mcp stop")
	}
	defer listener.Close()
	if hasSession(dataDir) {
		authorized, err := sessionAuthorized(ctx, app, dataDir, logger)
		if err != nil {
			return err
		}
		if authorized {
			return errAlreadyLoggedIn
		}
	}
	memory := &session.StorageMemory{}
	dispatcher := tg.NewUpdateDispatcher()
	accepted := qrlogin.OnLoginToken(dispatcher)
	client := telegram.NewClient(app.APIID, app.APIHash, telegram.Options{
		SessionStorage: memory, UpdateHandler: dispatcher, Logger: newGotdLogger(logger), Device: deviceConfig(),
	})
	var user *tg.User
	err = client.Run(ctx, func(ctx context.Context) error {
		authClient := client.Auth()
		qr := qrlogin.NewQR(client.API(), app.APIID, app.APIHash, qrlogin.Options{Migrate: client.MigrateTo})
		steps := loginSteps{
			exportQR:   func(ctx context.Context) (qrlogin.Token, error) { return qr.Export(ctx) },
			importQR:   qr.Import,
			qrAccepted: accepted,
			sendCode: func(ctx context.Context, phone string) (tg.AuthSentCodeClass, error) {
				return authClient.SendCode(ctx, phone, auth.SendCodeOptions{})
			},
			signIn: authClient.SignIn,
			passwordHint: func(ctx context.Context) (string, error) {
				p, err := client.API().AccountGetPassword(ctx)
				if err != nil {
					return "", err
				}
				return p.Hint, nil
			},
			checkPassword: authClient.Password,
			after:         time.After,
		}
		var err error
		user, err = runLogin(ctx, steps, method, out, answer)
		return err
	})
	if err != nil {
		return err
	}
	data, err := memory.LoadSession(ctx)
	if err != nil {
		return err
	}
	if err := (sessionFile{dir: dataDir}).StoreSession(ctx, data); err != nil {
		return err
	}
	store, err := OpenStore(dataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	if _, err := store.SetAccount(ctx, user.ID); err != nil {
		return err
	}
	return store.UpsertPeers(ctx, []StoredPeer{userPeer(user)})
}

// withSession connects with the stored session and runs f. A session Telegram ended is reported as errSessionGone.
func withSession(ctx context.Context, app AppConfig, dataDir string, logger *slog.Logger, f func(ctx context.Context, client *telegram.Client) error) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	client := telegram.NewClient(app.APIID, app.APIHash, telegram.Options{
		SessionStorage: sessionFile{dir: dataDir}, NoUpdates: true, Logger: newGotdLogger(logger), Device: deviceConfig(),
	})
	err := client.Run(ctx, func(ctx context.Context) error { return f(ctx, client) })
	if sessionEnded(err) {
		return errSessionGone
	}
	return err
}

var errSessionGone = errors.New("the Telegram session has ended")

func sessionAuthorized(ctx context.Context, app AppConfig, dataDir string, logger *slog.Logger) (bool, error) {
	var authorized bool
	err := withSession(ctx, app, dataDir, logger, func(ctx context.Context, client *telegram.Client) error {
		status, err := client.Auth().Status(ctx)
		authorized = err == nil && status.Authorized
		return err
	})
	if errors.Is(err, errSessionGone) {
		return false, nil
	}
	return authorized, err
}

// logoutAccount ends this computer's Telegram session on Telegram's side, then
// deletes the local session file. Only an explicit user choice calls it.
func logoutAccount(ctx context.Context, dataDir string, logger *slog.Logger) error {
	app, err := LoadAppConfig(dataDir)
	if err != nil {
		return err
	}
	if !hasSession(dataDir) {
		return nil
	}
	listener, err := ListenLoopback(app.Address())
	if err != nil {
		return errors.New("the bridge is running; stop it first with telegram-mcp stop")
	}
	defer listener.Close()
	err = withSession(ctx, app, dataDir, logger, func(ctx context.Context, client *telegram.Client) error {
		_, err := client.API().AuthLogOut(ctx)
		return err
	})
	if err != nil && !errors.Is(err, errSessionGone) {
		return fmt.Errorf("could not log out on Telegram: %w; you can end the session in Telegram under Settings › Devices", loginError(err))
	}
	return os.Remove(filepath.Join(dataDir, sessionFileName))
}
