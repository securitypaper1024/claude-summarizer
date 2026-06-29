package service

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	svc "github.com/kardianos/service"
)

// Program implements svc.Service interface for the daemon mode.
type Program struct {
	RunFunc func(ctx context.Context) error
	Logger  *slog.Logger
	ctx     context.Context
	cancel  context.CancelFunc
}

func (p *Program) Start(s svc.Service) error {
	if p.Logger == nil {
		p.Logger = slog.Default()
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	go func() {
		if err := p.RunFunc(p.ctx); err != nil {
			p.Logger.Error("service run returned error", "err", err)
		}
	}()
	return nil
}

func (p *Program) Stop(s svc.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	return nil
}

// Config describes how to register the Windows service.
type Config struct {
	Name        string
	DisplayName string
	Description string
	UserName    string // optional: account to run as
	Password    string // optional: required on Windows when UserName is set
	Arguments   []string
}

// Make builds a svc.Service from a program + config.
//
// kardianos v1.2.2's Config has no Password field, but its Windows installer
// reads the password from Option["Password"] (service_windows.go) and passes
// both UserName and Password to CreateService. If we don't supply the password
// here, CreateService validates the account with an empty password and fails
// with SCM error 1057 ("account name invalid or password invalid") — before
// any post-install sc.exe step can run. So we MUST thread the password through
// Option for Install() to succeed.
func Make(prog *Program, cfg Config) (svc.Service, error) {
	sc := &svc.Config{
		Name:        cfg.Name,
		DisplayName: cfg.DisplayName,
		Description: cfg.Description,
		UserName:    cfg.UserName,
		Arguments:   cfg.Arguments,
		Option: svc.KeyValue{
			"LogDirectory": filepath.Dir(os.Args[0]),
			"Password":     cfg.Password,
		},
	}
	s, err := svc.New(prog, sc)
	if err != nil {
		return nil, fmt.Errorf("init service: %w", err)
	}
	return s, nil
}

// ConfigureCredentials sets the service's logon account and password via sc.exe.
// No-op on non-Windows or when userName is empty.
func ConfigureCredentials(name, userName, password string) error {
	if runtime.GOOS != "windows" || userName == "" {
		return nil
	}
	// sc.exe config <name> obj= <user> password= <pwd>
	cmd := exec.Command("sc.exe", "config", name,
		"obj=", userName,
		"password=", password)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sc.exe config: %w; output: %s", err, string(out))
	}
	return nil
}
