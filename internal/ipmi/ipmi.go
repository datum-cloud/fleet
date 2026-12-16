package ipmi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/bougou/go-ipmi/pkg/client"
	"github.com/bougou/go-ipmi/pkg/types"
)

const (
	port              = 623
	maxPasswordLength = 20
	maxUserNameLength = 16
	requestTimeout    = 5 * time.Second
	requestRetries    = 2
	loginWithin       = time.Minute
	resetWithin       = 20 * time.Second
	closeWithin       = 2 * time.Second
)

var (
	ErrCredential  = errors.New("ipmi: the BMC credential does not fit IPMI, which takes a username of at most 16 bytes and a password of 1 to 20 bytes")
	ErrLogin       = errors.New("ipmi: the BMC and the site did not prove the same password to each other")
	ErrUnavailable = errors.New("ipmi: no IPMI session with the BMC was opened")
	ErrRefused     = errors.New("ipmi: the BMC refused the cold reset")
)

type Dial func(ctx context.Context, network, address string) (net.Conn, error)

func (d Dial) Dial(network, address string) (net.Conn, error) {
	return d(context.Background(), network, address)
}

func (d Dial) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d(ctx, network, address)
}

func ColdReset(ctx context.Context, endpoint, username, password string, dial Dial) error {
	u, err := url.Parse(endpoint)
	if err != nil || net.ParseIP(u.Hostname()) == nil {
		return errors.New("ipmi: the BMC endpoint names no IP address")
	}
	return coldReset(ctx, u.Hostname(), port, username, password, dial)
}

func coldReset(ctx context.Context, host string, port int, username, password string, dial Dial) error {
	if len(username) > maxUserNameLength || password == "" || len(password) > maxPasswordLength {
		return ErrCredential
	}
	bmc, err := client.NewClient(host, port, username, password)
	if err != nil {
		return ErrCredential
	}
	bmc.WithCipherSuiteID(types.CipherSuiteID17, types.CipherSuiteID3).WithMaxPrivilegeLevel(types.PrivilegeLevelAdministrator).
		WithTimeout(requestTimeout).WithRetry(requestRetries)
	if dial != nil {
		bmc.WithUDPProxy(dial)
	}
	login, cancel := context.WithTimeout(ctx, loginWithin)
	defer cancel()
	if err := bmc.Connect(login); err != nil {
		if strings.Contains(err.Error(), client.ErrRAKPAuthentication.Error()) {
			return ErrLogin
		}
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer func() {
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeWithin)
		defer cancel()
		_ = bmc.Close(closing)
	}()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	reset, cancelReset := context.WithTimeout(ctx, resetWithin)
	defer cancelReset()
	if err := bmc.ColdReset(reset); err != nil {
		if _, refused := types.IsResponseError(err); refused {
			return ErrRefused
		}
		slog.WarnContext(ctx, "the BMC did not answer the IPMI cold reset, so it may not have received it", "error", err)
	}
	return nil
}
