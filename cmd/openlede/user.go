package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/jcucci/openlede/internal/auth"
	"github.com/jcucci/openlede/internal/store"
)

func cmdUser(args []string) error {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: openlede user [list | add -username <name> [-name <display>] [-email <email>] [-role member|admin] [-timezone <tz>] [-password-stdin | -no-password] | passwd [-username] <name> | disable [-username] <name> | enable [-username] <name>]")
		os.Exit(1)
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fs := flag.NewFlagSet("user list", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.yaml")
		_ = fs.Parse(rest)

		_, st, err := loadApp(*cfgPath, false)
		if err != nil {
			return err
		}
		defer st.Close()
		return runUserList(context.Background(), st, os.Stdout)

	case "add":
		fs := flag.NewFlagSet("user add", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.yaml")
		username := fs.String("username", "", "login username / subject (required)")
		displayName := fs.String("name", "", "display name (defaults to username)")
		email := fs.String("email", "", "optional email address")
		role := fs.String("role", store.UserRoleMember, "user role (member or admin)")
		timezone := fs.String("timezone", "", "optional IANA timezone (e.g. America/New_York)")
		password := fs.String("password", "", "optional password (prefer interactive prompt or -password-stdin)")
		passwordStdin := fs.Bool("password-stdin", false, "read password from stdin")
		noPassword := fs.Bool("no-password", false, "create user without a local password (for proxy auth)")
		_ = fs.Parse(rest)

		targetUser := strings.TrimSpace(*username)
		if targetUser == "" && fs.NArg() > 0 {
			targetUser = strings.TrimSpace(fs.Arg(0))
		}

		_, st, err := loadApp(*cfgPath, false)
		if err != nil {
			return err
		}
		defer st.Close()

		return runUserAdd(context.Background(), st, os.Stdin, os.Stdout, userAddOptions{
			Username:      targetUser,
			DisplayName:   *displayName,
			Email:         *email,
			Role:          *role,
			Timezone:      *timezone,
			Password:      *password,
			PasswordStdin: *passwordStdin,
			NoPassword:    *noPassword,
		})

	case "passwd":
		fs := flag.NewFlagSet("user passwd", flag.ExitOnError)
		cfgPath := fs.String("config", "", "path to config.yaml")
		username := fs.String("username", "", "username or numeric user ID")
		password := fs.String("password", "", "optional new password (prefer interactive prompt or -password-stdin)")
		passwordStdin := fs.Bool("password-stdin", false, "read new password from stdin")
		_ = fs.Parse(rest)

		target := strings.TrimSpace(*username)
		if target == "" && fs.NArg() > 0 {
			target = strings.TrimSpace(fs.Arg(0))
		}
		if target == "" {
			return errors.New("username or user ID is required (e.g. openlede user passwd alice)")
		}

		_, st, err := loadApp(*cfgPath, false)
		if err != nil {
			return err
		}
		defer st.Close()

		return runUserPasswd(context.Background(), st, os.Stdin, os.Stdout, target, *password, *passwordStdin)

	case "disable":
		return cmdUserSetEnabled("disable", false, rest)

	case "enable":
		return cmdUserSetEnabled("enable", true, rest)

	default:
		return fmt.Errorf("unknown user subcommand %q (expected list, add, passwd, disable, or enable)", sub)
	}
}

func cmdUserSetEnabled(name string, enabled bool, rest []string) error {
	fs := flag.NewFlagSet("user "+name, flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.yaml")
	username := fs.String("username", "", "username or numeric user ID")
	_ = fs.Parse(rest)

	target := strings.TrimSpace(*username)
	if target == "" && fs.NArg() > 0 {
		target = strings.TrimSpace(fs.Arg(0))
	}
	if target == "" {
		return fmt.Errorf("username or user ID is required (e.g. openlede user %s alice)", name)
	}

	_, st, err := loadApp(*cfgPath, false)
	if err != nil {
		return err
	}
	defer st.Close()

	return runUserSetEnabled(context.Background(), st, os.Stdout, target, enabled)
}

type userAddOptions struct {
	Username      string
	DisplayName   string
	Email         string
	Role          string
	Timezone      string
	Password      string
	PasswordStdin bool
	NoPassword    bool
	HashFunc      func(string) (string, error)
}

func runUserList(ctx context.Context, st store.UserRepository, out io.Writer) error {
	users, err := st.ListUsers(ctx, false)
	if err != nil {
		return err
	}
	for _, u := range users {
		status := "enabled"
		if !u.Enabled {
			status = "disabled"
		}
		pwStatus := "no-password"
		if u.HasPassword {
			pwStatus = "password-set"
		}
		tz := u.Timezone
		if tz == "" {
			tz = "-"
		}
		lastSeen := "never"
		if u.LastSeenAt != nil && !u.LastSeenAt.IsZero() {
			lastSeen = u.LastSeenAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "[%d] %-18s %-20s %-6s %-8s %-12s tz=%-18s last_seen=%s\n",
			u.ID, u.ExternalSubject, u.DisplayName, u.Role, status, pwStatus, tz, lastSeen)
	}
	return nil
}

func runUserAdd(ctx context.Context, st store.UserRepository, in io.Reader, out io.Writer, opts userAddOptions) error {
	var subject string
	if opts.NoPassword {
		subject = strings.TrimSpace(opts.Username)
		if subject == "" {
			return errors.New("username is required (use -username <name>)")
		}
	} else {
		var err error
		subject, err = auth.NormalizeUsername(opts.Username)
		if err != nil {
			return err
		}
	}

	role := strings.ToLower(strings.TrimSpace(opts.Role))
	if role == "" {
		role = store.UserRoleMember
	}
	if role != store.UserRoleAdmin && role != store.UserRoleMember {
		return fmt.Errorf("role must be %q or %q", store.UserRoleAdmin, store.UserRoleMember)
	}

	var pwHash string
	if !opts.NoPassword {
		pw, err := readCLIPassword(in, out, opts.Password, opts.PasswordStdin)
		if err != nil {
			return err
		}
		if err := auth.ValidatePassword(pw); err != nil {
			return err
		}
		hashFn := opts.HashFunc
		if hashFn == nil {
			hashFn = auth.HashPassword
		}
		pwHash, err = hashFn(pw)
		if err != nil {
			return fmt.Errorf("hash password: %w", err)
		}
	}

	displayName := strings.TrimSpace(opts.DisplayName)
	if displayName == "" {
		displayName = subject
	}
	id, err := st.CreateUserWithPassword(ctx, store.User{
		ExternalSubject: subject,
		DisplayName:     displayName,
		Email:           strings.TrimSpace(opts.Email),
		Role:            role,
		Timezone:        strings.TrimSpace(opts.Timezone),
		Enabled:         true,
	}, pwHash)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "created user #%d: %s (%s, role=%s)\n", id, subject, displayName, role)
	return nil
}

func runUserPasswd(ctx context.Context, st store.Repository, in io.Reader, out io.Writer, target, flagPW string, fromStdin bool) error {
	return runUserPasswdWithHasher(ctx, st, in, out, target, flagPW, fromStdin, auth.HashPassword)
}

func runUserPasswdWithHasher(ctx context.Context, st store.Repository, in io.Reader, out io.Writer, target, flagPW string, fromStdin bool, hashFn func(string) (string, error)) error {
	user, err := resolveUserByTarget(ctx, st, target)
	if err != nil {
		return err
	}
	pw, err := readCLIPassword(in, out, flagPW, fromStdin)
	if err != nil {
		return err
	}
	if err := auth.ValidatePassword(pw); err != nil {
		return err
	}
	if hashFn == nil {
		hashFn = auth.HashPassword
	}
	pwHash, err := hashFn(pw)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	if err := st.SetUserPasswordHash(ctx, user.ID, pwHash); err != nil {
		return err
	}
	if err := st.DeleteUserSessions(ctx, user.ID); err != nil {
		return err
	}
	fmt.Fprintf(out, "updated password for user #%d (%s) and revoked existing sessions\n", user.ID, user.ExternalSubject)
	return nil
}

func runUserSetEnabled(ctx context.Context, st store.Repository, out io.Writer, target string, enabled bool) error {
	user, err := resolveUserByTarget(ctx, st, target)
	if err != nil {
		return err
	}
	found, err := st.SetUserEnabled(ctx, user.ID, enabled)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("user %q not found", target)
	}
	if !enabled {
		if err := st.DeleteUserSessions(ctx, user.ID); err != nil {
			return err
		}
		fmt.Fprintf(out, "disabled user #%d (%s) and revoked active sessions\n", user.ID, user.ExternalSubject)
		return nil
	}
	fmt.Fprintf(out, "enabled user #%d (%s)\n", user.ID, user.ExternalSubject)
	return nil
}

func resolveUserByTarget(ctx context.Context, st store.UserRepository, target string) (*store.User, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, errors.New("username or user ID is required")
	}
	if id, err := strconv.ParseInt(target, 10, 64); err == nil && id > 0 {
		u, err := st.GetUser(ctx, id)
		if err != nil {
			return nil, err
		}
		if u != nil {
			return u, nil
		}
	}
	u, err := st.GetUserBySubject(ctx, target)
	if err != nil {
		return nil, err
	}
	if u != nil {
		return u, nil
	}
	if lower := strings.ToLower(target); lower != target {
		u, err = st.GetUserBySubject(ctx, lower)
		if err != nil {
			return nil, err
		}
		if u != nil {
			return u, nil
		}
	}
	return nil, fmt.Errorf("user %q not found", target)
}

func readCLIPassword(in io.Reader, out io.Writer, flagVal string, fromStdin bool) (string, error) {
	if flagVal != "" {
		return flagVal, nil
	}
	if !fromStdin {
		if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			fmt.Fprint(out, "Password: ")
			pw1, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(out)
			if err != nil {
				return "", fmt.Errorf("read password: %w", err)
			}
			fmt.Fprint(out, "Confirm password: ")
			pw2, err := term.ReadPassword(int(f.Fd()))
			fmt.Fprintln(out)
			if err != nil {
				return "", fmt.Errorf("confirm password: %w", err)
			}
			if string(pw1) != string(pw2) {
				return "", errors.New("passwords do not match")
			}
			return string(pw1), nil
		}
	}
	if in == nil {
		return "", errors.New("no password provided (use interactive prompt or -password-stdin)")
	}
	reader := bufio.NewReader(in)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	pw := strings.TrimRight(line, "\r\n")
	if pw == "" {
		return "", errors.New("password cannot be empty")
	}
	return pw, nil
}
