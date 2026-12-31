package resolvers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	pkgauth "github.com/knovate211/pkg/auth"
)

// The user import, and the account lookup and insert it shares with adding a
// company recruiter.

// account is an existing users row, locked by the transaction that read it.
type account struct {
	id, email, name, role string
}

// linkOnly reports whether the account was made on someone's behalf by a
// scholarship form or a hiring invite. Such people sign in by emailed link; the
// password column holds a value nothing can match.
func (a *account) linkOnly() bool { return a.role == "applicant" || a.role == "candidate" }

// lockAccountByEmail finds the account for an address, ignoring letter case, or
// nil. Old data can hold several that differ only in case: the lower-case one
// wins, then the oldest. email must already be lower case.
func lockAccountByEmail(ctx context.Context, tx pgx.Tx, email string) (*account, error) {
	a := &account{}
	err := tx.QueryRow(ctx, `
		SELECT id::text, email, name, role FROM users
		WHERE  lower(email) = $1
		ORDER  BY (email = $1) DESC, created_at, id
		LIMIT  1
		FOR    UPDATE
	`, email).Scan(&a.id, &a.email, &a.name, &a.role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lookup account: %w", err)
	}
	return a, nil
}

// insertAccount creates an account and returns its id, or "" when the address
// was taken in the meantime. It never touches an existing row.
func insertAccount(ctx context.Context, tx pgx.Tx, email, name, hashed, role string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `
		INSERT INTO users (email, name, password, role) VALUES ($1, $2, $3, $4)
		ON CONFLICT (email) DO NOTHING
		RETURNING id::text
	`, email, name, hashed, role).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("create account: %w", err)
	}
	return id, nil
}

const (
	importCreated   = "account created"
	importActivated = "existing applicant account activated"
	importCourses   = "account already exists; courses added, nothing else changed"
	importNothing   = "account already exists; nothing to change"
)

// normalize cleans a row in place and returns what is wrong with it, or "".
// Name and password are checked later: an account that already exists needs
// neither.
func (row *importUserRow) normalize() string {
	row.Email = strings.ToLower(strings.TrimSpace(row.Email))
	row.Name = strings.TrimSpace(row.Name)
	row.Phone = strings.TrimSpace(row.Phone)
	row.Role = strings.ToLower(strings.TrimSpace(row.Role))
	if !validEmail(row.Email) {
		return "a valid email address is required"
	}
	if hasNull(append([]string{row.Name, row.Phone}, row.CourseIDs...)...) {
		return "the row contains a character that cannot be saved"
	}
	switch row.Role {
	case "":
		row.Role = "student"
	case "student", "recruiter", "admin":
	default:
		return "role must be student, recruiter or admin"
	}
	return ""
}

// bulkUpsertUsers imports each row on its own: a bad row is reported and the
// rest go in. An account somebody already uses only gains courses. Its name,
// password, role and phone are theirs, and a spreadsheet must not be able to
// reset an admin's password or turn them into a student.
func (h *AdminHandler) bulkUpsertUsers(ctx context.Context, rows []importUserRow, sendWelcome bool) []importRowResult {
	results := make([]importRowResult, 0, len(rows))
	for _, row := range rows {
		if msg := row.normalize(); msg != "" {
			results = append(results, importRowResult{Email: row.Email, Message: msg})
			continue
		}
		res, err := h.importUser(ctx, row)
		if err != nil {
			h.Log.Warn("import user failed", zap.String("email", row.Email), zap.Error(err))
			msg := err.Error()
			var pg *pgconn.PgError
			if errors.As(err, &pg) {
				msg = "could not save this row, please try again"
			}
			results = append(results, importRowResult{Email: row.Email, Message: msg})
			continue
		}
		if sendWelcome && res.PasswordApplied && h.Mailer != nil {
			// row.Password is the plaintext the admin generated; it exists only
			// here, which is the one moment we can tell the new user what it is.
			h.Mailer.notifyNewUser(row.Name, row.Email, row.Password)
			res.Emailed = h.Mailer.enabled()
		}
		results = append(results, res)
	}
	return results
}

// importUser applies one normalized row in one transaction, so a row reported
// as failed has changed nothing.
func (h *AdminHandler) importUser(ctx context.Context, row importUserRow) (importRowResult, error) {
	res := importRowResult{Email: row.Email}

	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin import: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	acc, err := lockAccountByEmail(ctx, tx, row.Email)
	if err != nil {
		return res, err
	}

	// Hashed only when it will be stored: bcrypt is slow on purpose, and a
	// re-import of a full class list needs none of it.
	hashed := ""
	if acc == nil || acc.linkOnly() {
		if row.Name == "" || row.Password == "" {
			return res, errors.New("name and password are required for a new account")
		}
		if hashed, err = pkgauth.HashPassword(row.Password); err != nil {
			return res, fmt.Errorf("hash password: %w", err)
		}
	}

	userID := ""
	if acc == nil {
		if userID, err = insertAccount(ctx, tx, row.Email, row.Name, hashed, row.Role); err != nil {
			return res, err
		}
		if userID == "" {
			// Created by someone else since the lookup: it is an existing
			// account now.
			if acc, err = lockAccountByEmail(ctx, tx, row.Email); err != nil {
				return res, err
			}
			if acc == nil {
				return res, errors.New("the account changed during the import, please try this row again")
			}
		} else {
			res.IsNewUser, res.PasswordApplied, res.Message = true, true, importCreated
		}
	}
	if acc != nil {
		userID = acc.id
		if acc.linkOnly() {
			// The address goes to lower case with it: login matches exactly, and
			// that is the address on the credentials sheet. No lower-case twin
			// can exist, or the lookup would have picked it.
			if _, err := tx.Exec(ctx, `
				UPDATE users SET email = $5, name = $2, password = $3, role = $4, updated_at = now()
				WHERE id = $1::uuid
			`, userID, row.Name, hashed, row.Role, row.Email); err != nil {
				return res, fmt.Errorf("activate account: %w", err)
			}
			res.PasswordApplied, res.Message = true, importActivated
		}
	}

	if res.PasswordApplied && row.Phone != "" {
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_profiles (user_id, phone)
			VALUES ($1::uuid, $2)
			ON CONFLICT (user_id) DO UPDATE SET phone = EXCLUDED.phone, updated_at = now()
		`, userID, row.Phone); err != nil {
			return res, fmt.Errorf("save phone: %w", err)
		}
	}

	var granted int64
	for _, courseID := range row.CourseIDs {
		if courseID = strings.TrimSpace(courseID); courseID == "" {
			continue
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO user_courses (user_id, course_id)
			VALUES ($1::uuid, $2)
			ON CONFLICT (user_id, course_id) DO NOTHING
		`, userID, courseID)
		if err != nil {
			return res, fmt.Errorf("grant course %q: %w", courseID, err)
		}
		granted += tag.RowsAffected()
	}
	if !res.PasswordApplied {
		res.Message = importNothing
		if granted > 0 {
			res.Message = importCourses
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("save account: %w", err)
	}
	res.Success = true
	return res, nil
}
