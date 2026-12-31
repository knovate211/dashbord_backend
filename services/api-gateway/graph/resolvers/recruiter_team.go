package resolvers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	pkgauth "github.com/knovate211/pkg/auth"
)

// Giving a person access to a company in one step: find or create their
// account, make it a recruiter, and add the membership. Admins only.
//
// It lives in the gateway, not in assessment-service, because accounts are
// created here everywhere else too (bulk import, hiring candidates, checkout).

const maxPersonName = 120

type addRecruiterRequest struct {
	Email             string `json:"email"`
	Name              string `json:"name"`
	Role              string `json:"role"` // recruiter | owner, within the company
	ConfirmRoleChange bool   `json:"confirm_role_change"`
}

type addRecruiterResult struct {
	UserID         string `json:"user_id"`
	Email          string `json:"email"`
	Name           string `json:"name"`
	Role           string `json:"role"`
	AccountCreated bool   `json:"account_created"`
	RoleChanged    bool   `json:"role_changed"`
	Emailed        bool   `json:"emailed"`
	// TemporaryPassword is set only when one was generated, and is never
	// stored, logged or audited: this response is the one place it appears.
	TemporaryPassword string `json:"temporary_password,omitempty"`

	company string
	// alreadyMember is true when only the member role was (re)written.
	alreadyMember bool
}

// teamError is a refusal the admin panel shows or reacts to.
type teamError struct {
	status      int
	msg, code   string
	currentRole string
}

func (e *teamError) Error() string { return e.msg }

// normalize cleans the request and returns a refusal for anything unusable.
func (req *addRecruiterRequest) normalize() *teamError {
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	req.Name = strings.TrimSpace(req.Name)
	if !validEmail(req.Email) {
		return &teamError{status: http.StatusBadRequest, msg: "enter a valid email address", code: "invalid_email"}
	}
	if utf8.RuneCountInString(req.Name) > maxPersonName {
		return &teamError{status: http.StatusBadRequest,
			msg: fmt.Sprintf("name can be at most %d characters", maxPersonName), code: "invalid_name"}
	}
	if hasNull(req.Name) {
		return &teamError{status: http.StatusBadRequest, msg: "name contains a character that cannot be saved", code: "invalid_name"}
	}
	switch req.Role {
	case "":
		req.Role = "recruiter"
	case "recruiter", "owner":
	default:
		return &teamError{status: http.StatusBadRequest, msg: "role must be recruiter or owner", code: "invalid_role"}
	}
	return nil
}

// validEmail is looksLikeEmail plus the limits that matter when the address
// becomes a sign-in name.
func validEmail(s string) bool {
	return len(s) <= 200 && looksLikeEmail(s) && !strings.ContainsAny(s, "\r\x00<>,;")
}

// POST /api/recruiter/companies/{companyId}/recruiters
func (h *RecruiterHandler) addRecruiter(w http.ResponseWriter, r *http.Request, companyID string) {
	if h.Pool == nil {
		writeErr(w, http.StatusServiceUnavailable, "adding recruiters is not available at the moment")
		return
	}
	var req addRecruiterRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if refusal := req.normalize(); refusal != nil {
		writeErrCode(w, refusal.status, refusal.msg, refusal.code, nil)
		return
	}

	res, err := h.provisionRecruiter(r.Context(), companyID, req)
	if err != nil {
		var refusal *teamError
		if !errors.As(err, &refusal) {
			h.Log.Error("add recruiter failed", zap.String("companyID", companyID), zap.Error(err))
			writeErr(w, http.StatusInternalServerError, "could not add the recruiter, please try again")
			return
		}
		var extra map[string]string
		if refusal.currentRole != "" {
			extra = map[string]string{"current_role": refusal.currentRole}
		}
		writeErrCode(w, refusal.status, refusal.msg, refusal.code, extra)
		return
	}

	recordAudit(r.Context(), h.Pool, h.Log, "company.member_added", res.UserID, res.Email, map[string]any{
		"company_id": companyID, "company": res.company, "member_role": res.Role,
		"account_created": res.AccountCreated, "role_changed": res.RoleChanged,
	})
	// Someone who was already on the team and got no new password has nothing
	// to be told.
	if !res.alreadyMember || res.TemporaryPassword != "" {
		res.Emailed = h.Mailer.notifyRecruiter(res.Name, res.Email, res.company, res.TemporaryPassword)
	}
	writeJSON(w, http.StatusOK, res)
}

// provisionRecruiter does the whole change in one transaction, so a failure
// never leaves a recruiter account without a company or a changed role behind.
func (h *RecruiterHandler) provisionRecruiter(ctx context.Context, companyID string, req addRecruiterRequest) (*addRecruiterResult, error) {
	res := &addRecruiterResult{Email: req.Email, Role: req.Role}

	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	err = tx.QueryRow(ctx, `SELECT name FROM companies WHERE id = $1 FOR SHARE`, companyID).Scan(&res.company)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &teamError{status: http.StatusNotFound, msg: "company not found", code: "company_not_found"}
	}
	if err != nil {
		return nil, fmt.Errorf("lookup company: %w", err)
	}

	acc, err := lockAccountByEmail(ctx, tx, req.Email)
	if err != nil {
		return nil, err
	}
	if acc == nil {
		if req.Name == "" {
			return nil, &teamError{status: http.StatusBadRequest,
				msg: "enter a name — there is no account with this email yet", code: "name_required"}
		}
		password, hashed, err := newPassword()
		if err != nil {
			return nil, err
		}
		id, err := insertAccount(ctx, tx, req.Email, req.Name, hashed, "recruiter")
		if err != nil {
			return nil, err
		}
		if id != "" {
			res.UserID, res.Name = id, req.Name
			res.AccountCreated, res.TemporaryPassword = true, password
		} else {
			// Somebody created this address a moment ago. Treat it like any
			// other existing account.
			if acc, err = lockAccountByEmail(ctx, tx, req.Email); err != nil {
				return nil, err
			}
			if acc == nil {
				return nil, errors.New("account vanished while being created")
			}
		}
	}

	if acc != nil {
		res.UserID, res.Email, res.Name = acc.id, acc.email, acc.name
		switch acc.role {
		case "recruiter", "admin":
			// Membership only.
		case "student", "applicant", "candidate":
			if !req.ConfirmRoleChange {
				return nil, &teamError{status: http.StatusConflict,
					msg:  "this email belongs to a " + acc.role + " account; confirm to turn it into a recruiter account",
					code: "role_change_needed", currentRole: acc.role}
			}
			// An applicant or candidate signs in by emailed link and has no
			// usable password, so they need one now. A student keeps theirs.
			// Login matches the address exactly, so theirs is also put in lower
			// case; no lower-case twin can exist, or it would have been found.
			var hashed, email any
			if acc.linkOnly() {
				password, hash, err := newPassword()
				if err != nil {
					return nil, err
				}
				hashed, email = hash, req.Email
				res.TemporaryPassword, res.Email = password, req.Email
			}
			if _, err := tx.Exec(ctx, `
				UPDATE users SET role = 'recruiter', password = COALESCE($2, password),
				                 email = COALESCE($3, email), updated_at = now()
				WHERE id = $1::uuid
			`, acc.id, hashed, email); err != nil {
				return nil, fmt.Errorf("change account role: %w", err)
			}
			res.RoleChanged = true
		default:
			return nil, &teamError{status: http.StatusConflict,
				msg:  "this email belongs to a " + acc.role + " account, which cannot be a recruiter",
				code: "role_not_allowed", currentRole: acc.role}
		}
	}

	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM company_members WHERE company_id = $1::uuid AND user_id = $2::uuid)
	`, companyID, res.UserID).Scan(&res.alreadyMember); err != nil {
		return nil, fmt.Errorf("lookup membership: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO company_members (company_id, user_id, role)
		VALUES ($1::uuid, $2::uuid, $3)
		ON CONFLICT (company_id, user_id) DO UPDATE SET role = EXCLUDED.role
	`, companyID, res.UserID, req.Role); err != nil {
		return nil, fmt.Errorf("add membership: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return res, nil
}

// newPassword generates a password and its hash.
func newPassword() (plain, hashed string, err error) {
	if plain, err = generatePassword(); err != nil {
		return "", "", fmt.Errorf("generate password: %w", err)
	}
	if hashed, err = pkgauth.HashPassword(plain); err != nil {
		return "", "", fmt.Errorf("hash password: %w", err)
	}
	return plain, hashed, nil
}

// audit records a company or results action. Without a pool there is nowhere to
// write it.
func (h *RecruiterHandler) audit(r *http.Request, action, targetID, targetEmail string, detail map[string]any) {
	if h.Pool == nil {
		return
	}
	recordAudit(r.Context(), h.Pool, h.Log, action, targetID, targetEmail, detail)
}

// auditMember is audit for a membership change, with the company's name and the
// person's email filled in.
func (h *RecruiterHandler) auditMember(r *http.Request, action, companyID, memberID string, detail map[string]any) {
	if h.Pool == nil {
		return
	}
	var company, email string
	_ = h.Pool.QueryRow(r.Context(), `
		SELECT COALESCE((SELECT name FROM companies WHERE id = $1::uuid), ''),
		       COALESCE((SELECT email FROM users WHERE id = $2::uuid), '')
	`, companyID, memberID).Scan(&company, &email)
	detail["company_id"], detail["company"] = companyID, company
	h.audit(r, action, memberID, email, detail)
}
