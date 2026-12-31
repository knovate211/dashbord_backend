package repository

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/knovate211/pkg/ids"
	assessmentv1 "github.com/knovate211/proto/assessment/v1"
)

// ErrForbidden is returned when a caller has no membership of the company that
// owns the target resource.
var ErrForbidden = errors.New("not authorized for this company")

// ErrNotFound is returned for a missing assessment, attempt or question.
var ErrNotFound = errors.New("not found")

// maxCompanyName is the longest company name accepted, in characters.
const maxCompanyName = 160

// companyWriteLock serialises creating and renaming companies. Names are unique
// ignoring case by a check rather than an index (existing data may already hold
// duplicates), so two writers must not run that check at the same time.
const companyWriteLock = `SELECT pg_advisory_xact_lock(hashtext('companies.name'))`

func cleanCompanyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalidf("company name is required")
	}
	if utf8.RuneCountInString(name) > maxCompanyName {
		return "", invalidf("company name can be at most %d characters", maxCompanyName)
	}
	return name, nil
}

// cleanURL accepts an empty value or an absolute http(s) address. Anything else
// would end up as a link on a page, where "javascript:" is not harmless.
func cleanURL(field, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", invalidf("%s must start with http:// or https://", field)
	}
	return raw, nil
}

// companySlug turns a name into a url-safe slug, falling back to "company" when
// nothing usable remains (a name written entirely in Devanagari, say).
func companySlug(name string) string {
	var b strings.Builder
	gap := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if gap && b.Len() > 0 {
				b.WriteByte('-')
			}
			gap = false
			b.WriteRune(r)
			continue
		}
		gap = true
	}
	if b.Len() == 0 {
		return "company"
	}
	return b.String()
}

// nextSlug picks base, or the first of base-2, base-3 … that is not taken.
func nextSlug(base string, taken map[string]bool) string {
	slug := base
	for n := 2; taken[slug]; n++ {
		slug = fmt.Sprintf("%s-%d", base, n)
	}
	return slug
}

// checkCompanyName refuses a name another company already uses, in any letter
// case. exceptID is the company being renamed, or "" on create.
func checkCompanyName(ctx context.Context, tx pgx.Tx, name, exceptID string) error {
	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM companies
		               WHERE lower(btrim(name)) = lower($1) AND id::text <> lower($2))
	`, name, exceptID).Scan(&exists); err != nil {
		return fmt.Errorf("check company name: %w", err)
	}
	if exists {
		return conflictf("a company with this name already exists")
	}
	return nil
}

// CreateCompany registers a partner company. The slug is always generated here;
// one sent by the client is ignored.
func (r *Repo) CreateCompany(ctx context.Context, req *assessmentv1.CreateCompanyRequest) (*assessmentv1.Company, error) {
	c := &assessmentv1.Company{}
	var err error
	if c.Name, err = cleanCompanyName(req.Name); err != nil {
		return nil, err
	}
	if c.Website, err = cleanURL("website", req.Website); err != nil {
		return nil, err
	}
	if c.LogoUrl, err = cleanURL("logo_url", req.LogoUrl); err != nil {
		return nil, err
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create company: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(ctx, companyWriteLock); err != nil {
		return nil, fmt.Errorf("lock companies: %w", err)
	}
	if err := checkCompanyName(ctx, tx, c.Name, ""); err != nil {
		return nil, err
	}

	base := companySlug(c.Name)
	taken := map[string]bool{}
	rows, err := tx.Query(ctx, `SELECT slug FROM companies WHERE slug = $1 OR slug LIKE $1 || '-%'`, base)
	if err != nil {
		return nil, fmt.Errorf("load company slugs: %w", err)
	}
	slugs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("load company slugs: %w", err)
	}
	for _, s := range slugs {
		taken[s] = true
	}

	// DO NOTHING rather than catching the unique violation: a slug taken by a
	// writer outside this function gives no row back, and the transaction is
	// still usable for the next suffix.
	var created time.Time
	for {
		c.Slug = nextSlug(base, taken)
		err = tx.QueryRow(ctx, `
			INSERT INTO companies (name, slug, logo_url, website)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (slug) DO NOTHING
			RETURNING id, created_at
		`, c.Name, c.Slug, c.LogoUrl, c.Website).Scan(&c.Id, &created)
		if !errors.Is(err, pgx.ErrNoRows) {
			break
		}
		taken[c.Slug] = true
	}
	if err != nil {
		return nil, fmt.Errorf("create company: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create company: %w", err)
	}
	c.CreatedAt = fmtTime(&created)
	return c, nil
}

// UpdateCompany changes the fields that were sent and leaves the rest alone.
func (r *Repo) UpdateCompany(ctx context.Context, req *assessmentv1.UpdateCompanyRequest) (*assessmentv1.Company, error) {
	if !ids.IsUUID(req.Id) {
		return nil, notFoundf("company not found")
	}
	name, website, logo := req.Name, req.Website, req.LogoUrl
	if name != nil {
		v, err := cleanCompanyName(*name)
		if err != nil {
			return nil, err
		}
		name = &v
	}
	if website != nil {
		v, err := cleanURL("website", *website)
		if err != nil {
			return nil, err
		}
		website = &v
	}
	if logo != nil {
		v, err := cleanURL("logo_url", *logo)
		if err != nil {
			return nil, err
		}
		logo = &v
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin update company: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if name != nil {
		if _, err := tx.Exec(ctx, companyWriteLock); err != nil {
			return nil, fmt.Errorf("lock companies: %w", err)
		}
		if err := checkCompanyName(ctx, tx, *name, req.Id); err != nil {
			return nil, err
		}
	}

	c := &assessmentv1.Company{}
	var created time.Time
	err = tx.QueryRow(ctx, `
		UPDATE companies SET
			name     = COALESCE($2, name),
			website  = COALESCE($3, website),
			logo_url = COALESCE($4, logo_url)
		WHERE id = $1
		RETURNING id, name, slug, logo_url, website, created_at
	`, req.Id, name, website, logo).Scan(&c.Id, &c.Name, &c.Slug, &c.LogoUrl, &c.Website, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFoundf("company not found")
	}
	if err != nil {
		return nil, fmt.Errorf("update company: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit update company: %w", err)
	}
	c.CreatedAt = fmtTime(&created)
	return c, nil
}

// ListCompanies returns every company, or only those the given user belongs to.
func (r *Repo) ListCompanies(ctx context.Context, req *assessmentv1.ListCompaniesRequest) (*assessmentv1.ListCompaniesResponse, error) {
	query := `
		SELECT c.id, c.name, c.slug, c.logo_url, c.website, c.created_at
		FROM   companies c
		ORDER  BY c.name`
	args := []any{}

	if req.UserId != "" {
		query = `
			SELECT c.id, c.name, c.slug, c.logo_url, c.website, c.created_at
			FROM   companies c
			JOIN   company_members m ON m.company_id = c.id AND m.user_id = $1
			ORDER  BY c.name`
		args = append(args, req.UserId)
	}

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list companies: %w", err)
	}
	defer rows.Close()

	out := &assessmentv1.ListCompaniesResponse{Companies: []*assessmentv1.Company{}}
	for rows.Next() {
		c := &assessmentv1.Company{}
		var created time.Time
		if err := rows.Scan(&c.Id, &c.Name, &c.Slug, &c.LogoUrl, &c.Website, &created); err != nil {
			return nil, fmt.Errorf("scan company: %w", err)
		}
		c.CreatedAt = fmtTime(&created)
		out.Companies = append(out.Companies, c)
	}
	return out, rows.Err()
}

// AddCompanyMember grants an existing recruiter or admin account access to a
// company's drives, or changes the member role of someone who already has it.
func (r *Repo) AddCompanyMember(ctx context.Context, req *assessmentv1.AddCompanyMemberRequest) error {
	role := defaultStr(req.Role, "recruiter")
	if role != "recruiter" && role != "owner" {
		return invalidf("role must be recruiter or owner")
	}
	if !ids.IsUUID(req.CompanyId) {
		return notFoundf("company not found")
	}
	if !ids.IsUUID(req.UserId) {
		return notFoundf("user not found")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin add company member: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var found bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM companies WHERE id = $1)`, req.CompanyId).Scan(&found); err != nil {
		return fmt.Errorf("lookup company: %w", err)
	}
	if !found {
		return notFoundf("company not found")
	}

	// Locked, so a demotion or delete running at the same moment cannot leave a
	// membership behind on an account that is no longer a recruiter.
	var accountRole string
	err = tx.QueryRow(ctx, `SELECT role FROM users WHERE id = $1 FOR SHARE`, req.UserId).Scan(&accountRole)
	if errors.Is(err, pgx.ErrNoRows) {
		return notFoundf("user not found")
	}
	if err != nil {
		return fmt.Errorf("lookup member account: %w", err)
	}
	if accountRole != "recruiter" && accountRole != "admin" {
		return conflictf("this account is a %s, not a recruiter", accountRole)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO company_members (company_id, user_id, role)
		VALUES ($1, $2, $3)
		ON CONFLICT (company_id, user_id) DO UPDATE SET role = EXCLUDED.role
	`, req.CompanyId, req.UserId, role); err != nil {
		return fmt.Errorf("add company member: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit add company member: %w", err)
	}
	return nil
}

// RemoveCompanyMember takes away one person's access to a company. The account
// itself, and any other membership, stays. Authorize reads the table on every
// request, so a token already issued stops working for this company at once.
func (r *Repo) RemoveCompanyMember(ctx context.Context, req *assessmentv1.RemoveCompanyMemberRequest) error {
	if !ids.IsUUID(req.CompanyId) || !ids.IsUUID(req.UserId) {
		return notFoundf("this person is not a member of the company")
	}
	ct, err := r.pool.Exec(ctx, `
		DELETE FROM company_members WHERE company_id = $1 AND user_id = $2
	`, req.CompanyId, req.UserId)
	if err != nil {
		return fmt.Errorf("remove company member: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return notFoundf("this person is not a member of the company")
	}
	return nil
}

// ListCompanyMembers joins the shared users table for display names.
func (r *Repo) ListCompanyMembers(ctx context.Context, companyID string) (*assessmentv1.ListCompanyMembersResponse, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT m.company_id, m.user_id, m.role,
		       COALESCE(u.email, ''), COALESCE(u.name, '')
		FROM   company_members m
		LEFT   JOIN users u ON u.id = m.user_id
		WHERE  m.company_id = $1
		ORDER  BY u.name
	`, companyID)
	if err != nil {
		return nil, fmt.Errorf("list company members: %w", err)
	}
	defer rows.Close()

	out := &assessmentv1.ListCompanyMembersResponse{Members: []*assessmentv1.CompanyMember{}}
	for rows.Next() {
		m := &assessmentv1.CompanyMember{}
		if err := rows.Scan(&m.CompanyId, &m.UserId, &m.Role, &m.Email, &m.Name); err != nil {
			return nil, fmt.Errorf("scan company member: %w", err)
		}
		out.Members = append(out.Members, m)
	}
	return out, rows.Err()
}

// Authorize answers whether a user may administer a company or one of its
// assessments. Admins pass unconditionally; recruiters must hold a membership
// row. A practice assessment (no owning company) is admin-only.
//
// The company id is always resolved from the assessment server-side — a
// company_id supplied by the client is never trusted for this decision.
func (r *Repo) Authorize(ctx context.Context, req *assessmentv1.AuthorizeRequest) (*assessmentv1.AuthorizeResponse, error) {
	if req.Role == "admin" {
		return &assessmentv1.AuthorizeResponse{Allowed: true}, nil
	}
	if req.Role != "recruiter" {
		return &assessmentv1.AuthorizeResponse{Allowed: false, Reason: "recruiter or admin role required"}, nil
	}

	companyID := req.CompanyId
	if req.AssessmentId != "" {
		owner, err := r.assessmentCompany(ctx, req.AssessmentId)
		if err != nil {
			return nil, err
		}
		if owner == "" {
			return &assessmentv1.AuthorizeResponse{Allowed: false, Reason: "platform assessments are admin-only"}, nil
		}
		companyID = owner
	}
	if companyID == "" {
		return &assessmentv1.AuthorizeResponse{Allowed: false, Reason: "no company scope"}, nil
	}

	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM company_members WHERE company_id = $1 AND user_id = $2)
	`, companyID, req.UserId).Scan(&exists)
	if err != nil {
		return nil, fmt.Errorf("check membership: %w", err)
	}
	if !exists {
		return &assessmentv1.AuthorizeResponse{Allowed: false, Reason: "not a member of the owning company"}, nil
	}
	return &assessmentv1.AuthorizeResponse{Allowed: true}, nil
}

// assessmentCompany returns the owning company id, or "" for a platform
// assessment.
func (r *Repo) assessmentCompany(ctx context.Context, assessmentID string) (string, error) {
	if !ids.IsUUID(assessmentID) {
		return "", ErrNotFound
	}
	var companyID *string
	err := r.pool.QueryRow(ctx, `SELECT company_id FROM assessments WHERE id = $1`, assessmentID).Scan(&companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup assessment company: %w", err)
	}
	if companyID == nil {
		return "", nil
	}
	return *companyID, nil
}

// AssessmentIDForAttempt lets the gateway authorize a recruiter action that
// names only an attempt.
func (r *Repo) AssessmentIDForAttempt(ctx context.Context, attemptID string) (string, error) {
	var id string
	err := r.pool.QueryRow(ctx, `SELECT assessment_id FROM attempts WHERE id = $1`, attemptID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup attempt assessment: %w", err)
	}
	return id, nil
}

// AssessmentIDForShortlist mirrors AssessmentIDForAttempt for shortlist routes.
func (r *Repo) AssessmentIDForShortlist(ctx context.Context, shortlistID string) (string, error) {
	var id string
	err := r.pool.QueryRow(ctx, `SELECT assessment_id FROM shortlists WHERE id = $1`, shortlistID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("lookup shortlist assessment: %w", err)
	}
	return id, nil
}
