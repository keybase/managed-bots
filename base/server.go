package base

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
	"github.com/keybase/go-keybase-chat-bot/kbchat"
	"github.com/keybase/go-keybase-chat-bot/kbchat/types/chat1"
	"golang.org/x/sync/errgroup"
)

type Handler interface {
	HandleCommand(context.Context, chat1.MsgSummary) error
	HandleNewConv(context.Context, chat1.ConvSummary) error
}

type Shutdowner interface {
	Shutdown() error
}

type Server struct {
	*DebugOutput
	sync.Mutex

	shutdownCh chan struct{}

	name         string
	announcement string
	awsOpts      *AWSOptions
	kbc          *kbchat.API
	botAdmins    []string
	multiDBDSN   *mysql.Config
	multi        *multi
	readSelf     bool

	feedbackMu   sync.Mutex
	feedbackLast map[string]time.Time

	runOptions kbchat.RunOptions
}

const (
	feedbackMinInterval = 30 * time.Second
	feedbackMaxRunes    = 5000
)

func NewServer(
	name, announcement string, awsOpts *AWSOptions, multiDBDSN *mysql.Config, readSelf bool,
	botAdmins []string, runOptions kbchat.RunOptions,
) *Server {
	return &Server{
		name:         name,
		announcement: announcement,
		awsOpts:      awsOpts,
		botAdmins:    botAdmins,
		feedbackLast: make(map[string]time.Time),
		shutdownCh:   make(chan struct{}),
		multiDBDSN:   multiDBDSN,
		readSelf:     readSelf,
		runOptions:   runOptions,
	}
}

func (s *Server) Name() string {
	return s.name
}

// RunBot runs a bot to completion and reports any fatal error to stdout and,
// when Start has configured chat error reporting, to the error conversation.
func RunBot(s *Server, run func() error) int {
	if err := run(); err != nil {
		s.ReportFatalError(err)
		return 3
	}
	return 0
}

func (s *Server) ReportFatalError(err error) {
	fmt.Printf("error running chat loop: %v\n", err)
	if s.DebugOutput == nil {
		return
	}
	s.Report("```fatal error running %s: %v```", s.name, err)
}

func (s *Server) GoWithRecover(eg *errgroup.Group, f func() error) {
	GoWithRecoverErrGroup(eg, s.DebugOutput, f)
}

func (s *Server) Shutdown() (err error) {
	defer s.Trace(&err, "Shutdown")()
	s.Lock()
	defer s.Unlock()
	if s.shutdownCh != nil {
		close(s.shutdownCh)
		s.shutdownCh = nil
		if err := s.kbc.Shutdown(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) HandleSignals(shutdowners ...Shutdowner) (err error) {
	signalCh := make(chan os.Signal, 1)
	signal.Notify(signalCh, os.Interrupt, os.Signal(syscall.SIGTERM))
	sig := <-signalCh
	defer s.Trace(&err, "HandleSignals: Received %q, shutting down", sig)()
	if err := s.Shutdown(); err != nil {
		s.Debug("Unable to shutdown server: %v", err)
	}
	for _, shutdowner := range shutdowners {
		if shutdowner != nil {
			done := make(chan struct{})
			go func() {
				defer func() { close(done) }()
				if err := shutdowner.Shutdown(); err != nil {
					s.Debug("Unable to shutdown shutdowner: %v", err)
				}
			}()
			select {
			case <-done:
				s.Debug("Shutdown: %T", shutdowner)
			case <-time.After(30 * time.Second):
				s.Debug("Shutdown: %T timed out, charging forward", shutdowner)
			}
		}
	}
	signal.Stop(signalCh)
	close(signalCh)
	return nil
}

func (s *Server) Start(errReportConv string) (kbc *kbchat.API, err error) {
	if s.kbc, err = kbchat.Start(s.runOptions); err != nil {
		return s.kbc, err
	}
	debugConfig := NewChatDebugOutputConfig(s.kbc, errReportConv)
	s.DebugOutput = NewDebugOutput("Server", debugConfig)
	if s.multiDBDSN != nil {
		db, err := sql.Open("mysql", s.multiDBDSN.FormatDSN())
		if err != nil {
			s.Errorf("failed to connect to Multi MySQL: %s", err)
			return nil, err
		}
		s.multi = newMulti(s.name, NewDB(db), debugConfig)
	}
	return s.kbc, nil
}

func (s *Server) AnnounceAndAdvertise(advert kbchat.Advertisement, running string) (err error) {
	if _, err := s.kbc.AdvertiseCommands(advert); err != nil {
		s.Errorf("advertise error: %s", err)
		return err
	}
	if s.announcement == "" {
		return nil
	}
	defer func() {
		if err != nil {
			s.Debug("SendAnnouncement: failed to announce to %q %v", s.announcement, err)
		}
	}()
	return SendByConvNameOrID(s.kbc, s.DebugOutput, s.announcement, "%s", running)
}

func (s *Server) Listen(handler Handler) (err error) {
	defer s.Trace(&err, "Listen")()
	sub, err := s.kbc.Listen(kbchat.ListenOptions{Convs: true})
	if err != nil {
		s.Errorf("Listen: failed to listen: %s", err)
		return err
	}
	s.Debug("startup success, listening for messages and convs...")
	s.Lock()
	shutdownCh := s.shutdownCh
	s.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-shutdownCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	eg := &errgroup.Group{}
	s.GoWithRecover(eg, func() error { return s.listenForMsgs(ctx, shutdownCh, sub, handler) })
	s.GoWithRecover(eg, func() error { return s.listenForConvs(ctx, shutdownCh, sub, handler) })
	s.GoWithRecover(eg, func() error { return s.multi.Heartbeat(shutdownCh) })
	if err := eg.Wait(); err != nil {
		s.Debug("wait error: %s", err)
		return err
	}
	return nil
}

func (s *Server) listenForMsgs(ctx context.Context, shutdownCh chan struct{}, sub *kbchat.Subscription, handler Handler) (err error) {
	for {
		select {
		case <-shutdownCh:
			s.Debug("listenForMsgs: shutting down")
			return nil
		default:
		}

		m, err := sub.Read()
		if err != nil {
			s.Debug("listenForMsgs: Read() error: %s", err)
			continue
		}
		if !s.multi.IsLeader() {
			s.Debug("listenForMsgs: ignoring message, not the leader")
			continue
		}

		msg := m.Message
		if msg.Sender.Username == s.kbc.GetUsername() && !s.readSelf {
			continue
		}

		if msg.Content.Text != nil {
			cmd := strings.TrimSpace(msg.Content.Text.Body)
			switch {
			case strings.HasPrefix(cmd, "!logsend"):
				if err := s.handleLogSend(msg); err != nil {
					s.Errorf("listenForMsgs: unable to handleLogSend: %v", err)
				}
				continue
			case strings.HasPrefix(cmd, "!botlog"):
				if err := s.handleBotLogs(msg); err != nil {
					s.Errorf("listenForMsgs: unable to handleBotLogs: %v", err)
				}
				continue
			case strings.HasPrefix(cmd, "!pprof"):
				if err := s.handlePProf(msg); err != nil {
					s.Errorf("listenForMsgs: unable to handlePProf: %v", err)
				}
				continue
			case strings.HasPrefix(cmd, "!stack"):
				if err := s.handleStack(msg); err != nil {
					s.Errorf("listenForMsgs: unable to handleStack: %v", err)
				}
				continue
			case strings.HasPrefix(cmd, fmt.Sprintf("!%s", feedbackCmd(s.kbc.GetUsername()))):
				s.handleFeedback(msg)
				continue
			}
		}

		err = s.safely("HandleCommand", func() error { return handler.HandleCommand(ctx, msg) })
		switch {
		case err == nil:
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			s.Debug("listenForMsgs: suppressing shutdown context error: %v", err)
		case errors.As(err, new(OAuthRequiredError)):
		default:
			s.ChatErrorf(msg.ConvID, "listenForMsgs: unable to HandleCommand: %v", err)
		}
	}
}

func (s *Server) listenForConvs(ctx context.Context, shutdownCh chan struct{}, sub *kbchat.Subscription, handler Handler) error {
	for {
		select {
		case <-shutdownCh:
			s.Debug("listenForConvs: shutting down")
			return nil
		default:
		}

		c, err := sub.ReadNewConvs()
		if err != nil {
			s.Debug("listenForConvs: ReadNewConvs() error: %s", err)
			continue
		}

		if !s.multi.IsLeader() {
			s.Debug("listenForMsgs: ignoring new conv, not the leader")
			continue
		}

		if err := s.safely("HandleNewConv", func() error { return handler.HandleNewConv(ctx, c.Conversation) }); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				s.Debug("listenForConvs: suppressing shutdown context error: %v", err)
				continue
			}
			s.Errorf("listenForConvs: unable to HandleNewConv: %v", err)
		}
	}
}

// safely runs f and converts a panic into an error, so one bad message can't
// take the whole bot down. The stack trace goes to the error conversation.
func (s *Server) safely(name string, f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			s.Errorf("panic in %s: %v stack trace: %s", name, r, debug.Stack())
			err = fmt.Errorf("panic in %s: %v", name, r)
		}
	}()
	return f()
}

// allowHiddenCommand limits the hidden admin commands to a direct message from
// a bot admin. Output from these commands can include logs and stacks that
// must not reach a team channel.
func (s *Server) allowHiddenCommand(msg chat1.MsgSummary) bool {
	return isHiddenCommandAllowed(s.botAdmins, s.kbc.GetUsername(), msg)
}

func isHiddenCommandAllowed(botAdmins []string, botUsername string, msg chat1.MsgSummary) bool {
	return slices.Contains(botAdmins, msg.Sender.Username) &&
		IsDirectPrivateMessage(botUsername, msg.Sender.Username, msg.Channel)
}

// feedbackAllowed rate-limits feedback per sender so the ops channel can't be flooded.
func (s *Server) feedbackAllowed(username string) bool {
	s.feedbackMu.Lock()
	defer s.feedbackMu.Unlock()
	now := time.Now()
	if last, ok := s.feedbackLast[username]; ok && now.Sub(last) < feedbackMinInterval {
		return false
	}
	s.feedbackLast[username] = now
	return true
}

func (s *Server) handleLogSend(msg chat1.MsgSummary) error {
	if !s.allowHiddenCommand(msg) {
		s.Debug("ignoring log send from @%s, botAdmins: %v",
			msg.Sender.Username, s.botAdmins)
		return nil
	}

	s.ChatEcho(msg.ConvID, "starting a log send...")
	cmd := s.kbc.Command("log", "send", "--no-confirm", "--feedback",
		fmt.Sprintf("managed-bot log requested by @%s", msg.Sender.Username),
		"-n", fmt.Sprintf("%d", 1024*1024*5)) // request a small amount so we don't get killed
	output, err := cmd.StdoutPipe()
	if err != nil {
		s.Errorf("unable to get output pipe: %v", err)
		return err
	}
	if err := cmd.Start(); err != nil {
		s.Errorf("unable to start command: %v", err)
		return err
	}
	outputBytes, err := io.ReadAll(output)
	if err != nil {
		s.Errorf("unable to read output: %v", err)
		return err
	}
	if len(outputBytes) > 0 {
		s.ChatEcho(msg.ConvID, "log send output: ```%v```", string(outputBytes))
	}
	if err := cmd.Wait(); err != nil {
		s.Errorf("unable to finish command: %v", err)
		return err
	}
	return nil
}

func (s *Server) handlePProf(msg chat1.MsgSummary) error {
	if !s.allowHiddenCommand(msg) {
		s.Debug("ignoring pprof from @%s, botAdmins: %v",
			msg.Sender.Username, s.botAdmins)
		return nil
	}

	toks, userErr, err := SplitTokens(msg.Content.Text.Body)
	if err != nil {
		return err
	} else if userErr != "" {
		s.ChatEcho(msg.ConvID, "%s", userErr)
		return nil
	}
	if len(toks) <= 1 {
		s.Errorf("must specify 'trace', 'cpu' or 'heap'. Try `!pprof cpu -d 5m`")
		return nil
	}
	// drop `!` from `!pprof`
	toks[0] = strings.TrimPrefix(toks[0], "!")
	subcommand := toks[1]
	switch subcommand {
	case "cpu", "heap", "trace":
	default:
		s.ChatEcho(msg.ConvID, "pprof subcommand must be one of: cpu, heap, trace")
		return nil
	}
	// Keybase CLI argument shapes (go/client/cmd_pprof.go):
	//   heap:        pprof heap <path>                 (no duration accepted)
	//   cpu, trace:  pprof <sub> -d <duration> <path>  (duration is a flag)
	// A positional duration makes the CLI exit 2.
	dur := 5 * time.Minute
	if len(toks) > 2 {
		if d, err := time.ParseDuration(toks[len(toks)-1]); err == nil {
			dur = d
		} else {
			s.ChatEcho(msg.ConvID, "invalid duration %q, using default of 5m", toks[len(toks)-1])
		}
	}
	if subcommand == "heap" {
		dur = 0
		toks = toks[:2]
	} else {
		toks = []string{toks[0], subcommand, "-d", dur.String()}
	}
	f, err := os.CreateTemp("", fmt.Sprintf("pprof-%s-*.out", subcommand))
	if err != nil {
		return fmt.Errorf("unable to create temp file: %v", err)
	}
	outfile := f.Name()
	_ = f.Close()
	toks = append(toks, outfile)

	s.ChatEcho(msg.ConvID, "starting pprof... %s", toks)
	cmd := s.kbc.Command(toks...)
	if err := cmd.Run(); err != nil {
		s.Errorf("unable to get run command: %v", err)
		_ = os.Remove(outfile)
		return err
	}
	GoWithRecover(s.DebugOutput, func() {
		time.Sleep(dur + time.Second)
		defer func() {
			// Cleanup after the file is sent.
			time.Sleep(time.Minute)
			s.Debug("cleaning up %s", outfile)
			if rmErr := os.Remove(outfile); rmErr != nil {
				s.Errorf("unable to clean up %s: %v", outfile, rmErr)
			}
		}()
		if _, err := s.kbc.SendAttachmentByConvID(msg.ConvID, outfile, ""); err != nil {
			s.Errorf("unable to send attachment profile: %v", err)
		}
	})
	return nil
}

func (s *Server) handleBotLogs(msg chat1.MsgSummary) error {
	if !s.allowHiddenCommand(msg) {
		s.Debug("ignoring bot log request from @%s, botAdmins: %v",
			msg.Sender.Username, s.botAdmins)
		return nil
	}

	if s.awsOpts == nil {
		return fmt.Errorf("AWS not properly configured")
	}

	s.ChatEcho(msg.ConvID, "fetching logs from cloud watch")
	logs, err := GetLatestCloudwatchLogs(s.awsOpts.AWSRegion, s.awsOpts.CloudWatchLogGroup)
	if err != nil {
		return err
	}
	logBytes := []byte(strings.Join(logs, "\n"))

	return s.kbfsDebugOutput(msg, logBytes, "botlogs")
}

func (s *Server) handleStack(msg chat1.MsgSummary) error {
	if !s.allowHiddenCommand(msg) {
		s.Debug("ignoring stack from @%s, botAdmins: %v",
			msg.Sender.Username, s.botAdmins)
		return nil
	}

	stack := getStackBuffer(true)

	return s.kbfsDebugOutput(msg, stack, "stack")
}

func (s *Server) handleFeedback(msg chat1.MsgSummary) {
	toks := strings.Split(strings.TrimSpace(msg.Content.Text.Body), " ")
	if len(toks) < 3 {
		s.ChatEcho(msg.ConvID, "Woah there @%s, I can't deliver a blank message...not again. What did you want to say?",
			msg.Sender.Username)
		return
	}
	if !s.feedbackAllowed(msg.Sender.Username) {
		s.ChatEcho(msg.ConvID, "Thanks @%s, but you just sent feedback. Give it a minute and try again.",
			msg.Sender.Username)
		return
	}
	body := strings.Join(toks[2:], " ")
	if utf8.RuneCountInString(body) > feedbackMaxRunes {
		body = string([]rune(body)[:feedbackMaxRunes]) + "..."
	}
	s.Report("Feedback from @%s:\n ```%s```", msg.Sender.Username, EscapeCodeBlock(body))
	s.ChatEcho(msg.ConvID, "Roger that @%s, passed this along to my humans :robot_face:",
		msg.Sender.Username)
}

func (s *Server) kbfsDebugOutput(msg chat1.MsgSummary, data []byte, operation string) error {
	tld := "private"
	if msg.Channel.MembersType == "team" {
		tld = "team"
	}

	folder := fmt.Sprintf("/keybase/%s/%s/%s", tld, msg.Channel.Name, operation)
	if err := s.runOptions.Command("fs", "mkdir", folder).Run(); err != nil {
		return fmt.Errorf("kbfsOutput: failed to make directory %s: %s", folder, err)
	}
	// A private temp directory avoids a predictable, shared path that another
	// local user could pre-create as a symlink.
	tmpDir, err := os.MkdirTemp("", operation+"-*")
	if err != nil {
		return fmt.Errorf("kbfsOutput: failed to make temp directory: %s", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			s.Errorf("unable to clean up %s: %v", tmpDir, rmErr)
		}
	}()
	fileName := fmt.Sprintf("%s-%d.txt", operation, time.Now().Unix())
	filePath := filepath.Join(tmpDir, fileName)
	if err := os.WriteFile(filePath, data, 0o600); err != nil {
		return fmt.Errorf("kbfsOutput: failed to write %s output: %s", operation, err)
	}
	if err := s.runOptions.Command("fs", "mv", filePath, folder).Run(); err != nil {
		return fmt.Errorf("kbfsOutput: failed to move %s output: %s", operation, err)
	}
	destFilePath := fmt.Sprintf("%s/%s", folder, fileName)

	s.ChatEcho(msg.ConvID, "%s output: %s", operation, destFilePath)

	return nil
}
