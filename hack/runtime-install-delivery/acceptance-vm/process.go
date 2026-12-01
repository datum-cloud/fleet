package acceptancevm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"go.datum.net/fleet/internal/guestinstall"
)

type ownedCommand struct {
	command  *exec.Cmd
	done     chan struct{}
	err      error
	killOnce sync.Once
	killErr  error
}

func startCommand(ctx context.Context, executable string, args []string, logPath string) (*ownedCommand, error) {
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	command := exec.CommandContext(ctx, executable, args...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process := &ownedCommand{command: command, done: make(chan struct{})}
	command.Cancel = process.kill
	command.Stdout, command.Stderr = log, log
	if err := command.Start(); err != nil {
		log.Close()
		return nil, errors.New("owned process start failed")
	}
	go func() { process.err = command.Wait(); log.Close(); close(process.done) }()
	return process, nil
}

func (process *ownedCommand) kill() error {
	process.killOnce.Do(func() {
		if err := process.command.Process.Kill(); !errors.Is(err, os.ErrProcessDone) {
			process.killErr = err
		}
	})
	return process.killErr
}

func (process *ownedCommand) stop(ctx context.Context) error {
	select {
	case <-process.done:
		return process.waitGroupGone(ctx)
	default:
	}
	if err := process.kill(); err != nil {
		return errors.Join(errors.New("owned process termination failed"), err)
	}
	select {
	case <-process.done:
		return process.waitGroupGone(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (process *ownedCommand) waitGroupGone(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := syscall.Kill(-process.command.Process.Pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil {
			return errors.Join(errors.New("owned process group absence unknown"), err)
		}
		select {
		case <-ctx.Done():
			return errors.Join(errors.New("process group remains after leader exit; refusing to signal a potentially reused group"), ctx.Err())
		case <-ticker.C:
		}
	}
}

type qmpSession struct {
	connection net.Conn
	events     chan PowerEvent
	done       chan struct{}
	mu         sync.Mutex
	err        error
}

func connectQMP(ctx context.Context, path string, process *ownedCommand, logPath string) (*qmpSession, error) {
	var connection net.Conn
	var err error
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for connection == nil {
		connection, err = (&net.Dialer{}).DialContext(ctx, "unix", path)
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-process.done:
			return nil, errors.New("QEMU exited before QMP")
		case <-ticker.C:
		}
	}
	connection.SetDeadline(time.Now().Add(5 * time.Second))
	scanner := bufio.NewScanner(connection)
	scanner.Buffer(make([]byte, 4096), 64<<10)
	if !scanner.Scan() {
		connection.Close()
		return nil, errors.New("QMP greeting missing")
	}
	var greeting struct {
		QMP json.RawMessage `json:"QMP"`
	}
	if guestinstall.Decode(scanner.Bytes(), &greeting) != nil || len(greeting.QMP) == 0 {
		connection.Close()
		return nil, errors.New("invalid QMP greeting")
	}
	if err := json.NewEncoder(connection).Encode(map[string]string{"execute": "qmp_capabilities", "id": "capabilities"}); err != nil {
		connection.Close()
		return nil, err
	}
	if !scanner.Scan() {
		connection.Close()
		return nil, errors.New("QMP capabilities missing")
	}
	var response struct {
		Return json.RawMessage `json:"return"`
		ID     string          `json:"id"`
	}
	if guestinstall.Decode(scanner.Bytes(), &response) != nil || string(response.Return) != "{}" || response.ID != "capabilities" {
		connection.Close()
		return nil, errors.New("QMP capabilities rejected")
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		connection.Close()
		return nil, err
	}
	connection.SetDeadline(time.Time{})
	session := &qmpSession{connection: connection, events: make(chan PowerEvent, 32), done: make(chan struct{})}
	go func() {
		defer close(session.done)
		defer log.Close()
		for scanner.Scan() {
			raw := append([]byte(nil), scanner.Bytes()...)
			var envelope map[string]json.RawMessage
			if json.Unmarshal(raw, &envelope) != nil {
				session.setError(errors.New("malformed QMP message"))
				return
			}
			if _, ok := envelope["event"]; !ok {
				if _, failed := envelope["error"]; failed {
					session.setError(errors.New("QMP command rejected"))
					return
				}
				continue
			}
			if _, err := log.Write(append(raw, '\n')); err != nil {
				session.setError(err)
				return
			}
			event, err := ParsePowerEvent(raw)
			if err != nil {
				session.setError(err)
				return
			}
			if event != PowerUnknown {
				select {
				case session.events <- event:
				default:
					session.setError(errors.New("QMP event overflow"))
					return
				}
			}
		}
		session.setError(scanner.Err())
	}()
	if err := json.NewEncoder(connection).Encode(map[string]string{"execute": "cont", "id": "start"}); err != nil {
		connection.Close()
		return session, err
	}
	return session, nil
}

func (session *qmpSession) setError(err error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.err = err
}
func (session *qmpSession) failure() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.err
}
