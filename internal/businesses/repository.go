package businesses

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/VatsalRangoonwala/AI-BOS-backend/internal/audit"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const invitationIdempotencyTTL = 24 * time.Hour

type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// CreateBusinessWithMember atomically creates a business tenant and assigns the caller as owner.
func (r *Repository) CreateBusinessWithMember(ctx context.Context, biz *Business, userID string) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	now := time.Now().UTC()
	biz.CreatedAt = now
	biz.UpdatedAt = now
	if biz.ID == "" {
		biz.ID = uuid.NewString()
	}
	if biz.Status == "" {
		biz.Status = "active"
	}
	if biz.Timezone == "" {
		biz.Timezone = "Asia/Kolkata"
	}
	if biz.Currency == "" {
		biz.Currency = "INR"
	}
	if biz.InvoicePrefix == "" {
		biz.InvoicePrefix = "INV-"
	}
	if biz.InvoiceSequence == 0 {
		biz.InvoiceSequence = 1001
	}

	insertBizQuery := `
		INSERT INTO businesses (
			id, name, legal_name, phone, address, timezone,
			currency, invoice_prefix, invoice_sequence, status, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`
	_, err = tx.Exec(ctx, insertBizQuery,
		biz.ID,
		biz.Name,
		biz.LegalName,
		biz.Phone,
		biz.Address,
		biz.Timezone,
		biz.Currency,
		biz.InvoicePrefix,
		biz.InvoiceSequence,
		biz.Status,
		biz.CreatedAt,
		biz.UpdatedAt,
	)
	if err != nil {
		return fmt.Errorf("insert business: %w", err)
	}

	insertMemQuery := `
		INSERT INTO memberships (
			id, business_id, user_id, role, status, accepted_at, created_at, updated_at
		) VALUES ($1, $2, $3, 'owner', 'active', $4, $4, $4)
	`
	_, err = tx.Exec(ctx, insertMemQuery, uuid.NewString(), biz.ID, userID, now)
	if err != nil {
		return fmt.Errorf("insert owner membership: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO subscriptions (
			id, business_id, plan_id, plan_key, provider, status, total_count, paid_count, current_period_start, created_at, updated_at
		)
		SELECT gen_random_uuid(), $1, p.id, p.plan_key, 'internal', 'active', 0, 0, $2, $2, $2
		FROM plans p
		WHERE p.plan_key = 'free'
	`, biz.ID, now); err != nil {
		return fmt.Errorf("seed free subscription: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit business transaction: %w", err)
	}
	return nil
}

// CheckUserEmailVerified confirms the caller exists, is active, and has verified their email.
func (r *Repository) CheckUserEmailVerified(ctx context.Context, userID string) error {
	var status string
	var verifiedAt *time.Time
	err := r.pool.QueryRow(ctx, `
		SELECT status, verified_at
		FROM users
		WHERE id = $1
	`, userID).Scan(&status, &verifiedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotBusinessMember
		}
		return fmt.Errorf("check user email verified: %w", err)
	}
	if status == "unverified" || verifiedAt == nil {
		return ErrEmailNotVerified
	}
	if status != "active" {
		return ErrUnauthorizedAction
	}
	return nil
}

// GetBusinessByID scopes the fetch to verify caller's active membership and verified account.
func (r *Repository) GetBusinessByID(ctx context.Context, businessID string, callerUserID string) (*Business, string, error) {
	query := `
		SELECT b.id, b.name, b.legal_name, b.phone, b.address, b.timezone,
		       b.currency, b.invoice_prefix, b.invoice_sequence, b.status, b.created_at, b.updated_at,
		       m.role, u.status, u.verified_at
		FROM businesses b
		INNER JOIN memberships m ON m.business_id = b.id
		INNER JOIN users u ON u.id = m.user_id
		WHERE b.id = $1 AND m.user_id = $2 AND m.status = 'active'
	`
	var b Business
	var role string
	var userStatus string
	var verifiedAt *time.Time
	err := r.pool.QueryRow(ctx, query, businessID, callerUserID).Scan(
		&b.ID,
		&b.Name,
		&b.LegalName,
		&b.Phone,
		&b.Address,
		&b.Timezone,
		&b.Currency,
		&b.InvoicePrefix,
		&b.InvoiceSequence,
		&b.Status,
		&b.CreatedAt,
		&b.UpdatedAt,
		&role,
		&userStatus,
		&verifiedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", ErrBusinessNotFound
		}
		return nil, "", fmt.Errorf("get business by id: %w", err)
	}
	if userStatus == "unverified" || verifiedAt == nil {
		return nil, "", ErrEmailNotVerified
	}
	if userStatus != "active" {
		return nil, "", ErrBusinessNotFound
	}
	return &b, role, nil
}

type UpdateBusinessInput struct {
	Name          *string
	LegalName     *string
	Phone         *string
	Address       *string
	Timezone      *string
	InvoicePrefix *string
}

// UpdateBusiness updates business tenant metadata if caller has owner role.
func (r *Repository) UpdateBusiness(ctx context.Context, businessID string, callerUserID string, input UpdateBusinessInput) (*Business, error) {
	// First check membership & role
	biz, role, err := r.GetBusinessByID(ctx, businessID, callerUserID)
	if err != nil {
		return nil, err
	}
	if role != "owner" {
		return nil, ErrUnauthorizedAction
	}

	if input.Name != nil {
		biz.Name = *input.Name
	}
	if input.LegalName != nil {
		biz.LegalName = input.LegalName
	}
	if input.Phone != nil {
		biz.Phone = input.Phone
	}
	if input.Address != nil {
		biz.Address = input.Address
	}
	if input.Timezone != nil {
		biz.Timezone = *input.Timezone
	}
	if input.InvoicePrefix != nil {
		biz.InvoicePrefix = *input.InvoicePrefix
	}
	biz.UpdatedAt = time.Now().UTC()

	query := `
		UPDATE businesses
		SET name = $2, legal_name = $3, phone = $4, address = $5,
		    timezone = $6, invoice_prefix = $7, updated_at = $8
		WHERE id = $1
	`
	_, err = r.pool.Exec(ctx, query,
		biz.ID,
		biz.Name,
		biz.LegalName,
		biz.Phone,
		biz.Address,
		biz.Timezone,
		biz.InvoicePrefix,
		biz.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("update business: %w", err)
	}

	return biz, nil
}

// ListBusinessesForUser returns all businesses where the verified user has active membership.
func (r *Repository) ListBusinessesForUser(ctx context.Context, userID string) ([]UserBusinessSummary, error) {
	query := `
		SELECT b.id, b.name, m.role, m.status
		FROM businesses b
		INNER JOIN memberships m ON m.business_id = b.id
		INNER JOIN users u ON u.id = m.user_id
		WHERE m.user_id = $1 AND m.status = 'active'
		  AND u.status = 'active' AND u.verified_at IS NOT NULL
		ORDER BY b.created_at ASC
	`
	rows, err := r.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("list user businesses: %w", err)
	}
	defer rows.Close()

	var summaries []UserBusinessSummary
	for rows.Next() {
		var s UserBusinessSummary
		if err := rows.Scan(&s.BusinessID, &s.BusinessName, &s.Role, &s.Status); err != nil {
			return nil, fmt.Errorf("scan user business: %w", err)
		}
		summaries = append(summaries, s)
	}
	return summaries, nil
}

// ListPendingInvitationsForUser returns pending membership invitations for the user.
func (r *Repository) ListPendingInvitationsForUser(ctx context.Context, userID string) ([]PendingInvitation, error) {
	query := `
		SELECT m.id, m.business_id, b.name, m.role, m.status, m.invited_at, m.created_at
		FROM memberships m
		INNER JOIN businesses b ON b.id = m.business_id
		WHERE m.user_id = $1 AND m.status = 'invited' AND b.status = 'active'
		ORDER BY m.created_at DESC, m.id DESC
	`
	rows, err := r.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("list pending invitations: %w", err)
	}
	defer rows.Close()

	invitations := make([]PendingInvitation, 0)
	for rows.Next() {
		var inv PendingInvitation
		if err := rows.Scan(&inv.ID, &inv.BusinessID, &inv.BusinessName, &inv.Role, &inv.Status, &inv.InvitedAt, &inv.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan pending invitation: %w", err)
		}
		invitations = append(invitations, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending invitations: %w", err)
	}
	return invitations, nil
}

// AcceptInvitation activates a pending membership invitation belonging to the authenticated user.
func (r *Repository) AcceptInvitation(ctx context.Context, userID, invitationID string, idempotencyKey *string, meta RequestMeta) (*MemberDetail, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin accept invitation tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var member MemberDetail
	var bizStatus string
	var verifiedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT m.id, m.business_id, m.user_id, m.role, m.status, m.created_at, m.updated_at,
		       b.status,
		       u.id, u.email, u.full_name, u.status, u.verified_at
		FROM memberships m
		INNER JOIN businesses b ON b.id = m.business_id
		INNER JOIN users u ON u.id = m.user_id
		WHERE m.id = $1 AND m.user_id = $2
		FOR UPDATE OF m
	`, invitationID, userID).Scan(
		&member.ID, &member.BusinessID, &member.UserID, &member.Role, &member.Status, &member.CreatedAt, &member.UpdatedAt,
		&bizStatus,
		&member.User.ID, &member.User.Email, &member.User.FullName, &member.User.Status, &verifiedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrInvitationNotFound
		}
		return nil, fmt.Errorf("fetch invitation for accept: %w", err)
	}
	if member.User.Status == "unverified" || verifiedAt == nil {
		return nil, ErrEmailNotVerified
	}
	if member.User.Status != "active" {
		return nil, ErrUnauthorizedAction
	}

	endpoint := "members.accept_invitation:" + invitationID
	reqHash := hashInvitationAccept(invitationID, userID)
	if idempotencyKey != nil && *idempotencyKey != "" {
		var storedHash string
		var storedBody []byte
		idemErr := tx.QueryRow(ctx, `
			SELECT request_hash, response_body
			FROM idempotency_keys
			WHERE business_id = $1 AND endpoint = $2 AND idempotency_key = $3 AND expires_at > NOW()
		`, member.BusinessID, endpoint, *idempotencyKey).Scan(&storedHash, &storedBody)
		if idemErr == nil {
			if storedHash != reqHash {
				return nil, ErrIdempotencyConflict
			}
			var replayed MemberDetail
			if err := json.Unmarshal(storedBody, &replayed); err != nil {
				return nil, fmt.Errorf("decode idempotent invitation response: %w", err)
			}
			return &replayed, nil
		} else if !errors.Is(idemErr, pgx.ErrNoRows) {
			return nil, fmt.Errorf("check accept invitation idempotency: %w", idemErr)
		}
	}

	if bizStatus != "active" {
		return nil, ErrBusinessSuspended
	}
	if member.Status != "invited" {
		return nil, ErrInvitationNotPending
	}

	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		UPDATE memberships
		SET status = 'active',
		    accepted_at = COALESCE(accepted_at, $3),
		    updated_at = $3
		WHERE id = $1 AND user_id = $2
	`, invitationID, userID, now); err != nil {
		return nil, fmt.Errorf("activate invitation membership: %w", err)
	}

	member.Status = "active"
	member.UpdatedAt = now

	if err := audit.LogTx(ctx, tx, audit.Entry{
		BusinessID:    &member.BusinessID,
		UserID:        &userID,
		Action:        "member.invitation_accepted",
		AggregateType: "member",
		AggregateID:   &member.ID,
		Metadata:      map[string]any{"role": member.Role},
		RequestID:     meta.RequestID,
		IPAddress:     meta.IPAddress,
		UserAgent:     meta.UserAgent,
	}); err != nil {
		return nil, err
	}

	if idempotencyKey != nil && *idempotencyKey != "" {
		payload, err := json.Marshal(member)
		if err != nil {
			return nil, fmt.Errorf("marshal idempotent invitation response: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO idempotency_keys (
				id, business_id, user_id, idempotency_key, endpoint, request_hash, status_code, response_body, expires_at, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, 200, $7, $8, $9)
			ON CONFLICT (business_id, endpoint, idempotency_key) DO UPDATE SET
				request_hash = EXCLUDED.request_hash,
				status_code = EXCLUDED.status_code,
				response_body = EXCLUDED.response_body,
				expires_at = EXCLUDED.expires_at
		`, uuid.NewString(), member.BusinessID, userID, *idempotencyKey, endpoint, reqHash, payload, now.Add(invitationIdempotencyTTL), now); err != nil {
			return nil, fmt.Errorf("save accept invitation idempotency: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit accept invitation tx: %w", err)
	}
	return &member, nil
}

func hashInvitationAccept(invitationID, userID string) string {
	sum := sha256.Sum256([]byte(invitationID + ":" + userID))
	return hex.EncodeToString(sum[:])
}

// ListMembers returns all members for a business if caller is an active member.
func (r *Repository) ListMembers(ctx context.Context, businessID string, callerUserID string) ([]MemberDetail, error) {
	// Verify caller belongs to business
	_, _, err := r.GetBusinessByID(ctx, businessID, callerUserID)
	if err != nil {
		return nil, err
	}

	query := `
		SELECT m.id, m.business_id, m.user_id, m.role, m.status, m.created_at, m.updated_at,
		       u.id, u.email, u.full_name, u.status
		FROM memberships m
		INNER JOIN users u ON u.id = m.user_id
		WHERE m.business_id = $1
		ORDER BY m.created_at ASC
	`
	rows, err := r.pool.Query(ctx, query, businessID)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	defer rows.Close()

	var members []MemberDetail
	for rows.Next() {
		var m MemberDetail
		err := rows.Scan(
			&m.ID,
			&m.BusinessID,
			&m.UserID,
			&m.Role,
			&m.Status,
			&m.CreatedAt,
			&m.UpdatedAt,
			&m.User.ID,
			&m.User.Email,
			&m.User.FullName,
			&m.User.Status,
		)
		if err != nil {
			return nil, fmt.Errorf("scan member: %w", err)
		}
		members = append(members, m)
	}
	return members, nil
}

// InviteMember invites a user by email to the business. Caller must be owner.
func (r *Repository) InviteMember(ctx context.Context, businessID string, callerUserID string, inviteeEmail string, role string) (*MemberDetail, error) {
	_, callerRole, err := r.GetBusinessByID(ctx, businessID, callerUserID)
	if err != nil {
		return nil, err
	}
	if callerRole != "owner" {
		return nil, ErrUnauthorizedAction
	}

	// Find or identify user by email
	var targetUser UserSummary
	findUserQuery := `SELECT id, email, full_name, status FROM users WHERE LOWER(email) = LOWER($1)`
	err = r.pool.QueryRow(ctx, findUserQuery, inviteeEmail).Scan(&targetUser.ID, &targetUser.Email, &targetUser.FullName, &targetUser.Status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errors.New("user with this email does not exist yet; user must register before invitation")
		}
		return nil, fmt.Errorf("find user for invite: %w", err)
	}

	now := time.Now().UTC()
	memberID := uuid.NewString()

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin invite member tx: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	insertQuery := `
		INSERT INTO memberships (id, business_id, user_id, role, status, invited_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'invited', $5, $5, $5)
	`
	_, err = tx.Exec(ctx, insertQuery, memberID, businessID, targetUser.ID, role, now)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrMemberAlreadyExists
		}
		return nil, fmt.Errorf("insert invitation: %w", err)
	}

	outboxPayload, err := json.Marshal(map[string]any{
		"memberId": memberID,
		"userId":   targetUser.ID,
		"fullName": targetUser.FullName,
		"email":    targetUser.Email,
		"role":     role,
	})
	if err != nil {
		outboxPayload = []byte("{}")
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox_events (
			id, business_id, aggregate_type, aggregate_id, event_type, payload, available_at, created_at
		) VALUES ($1, $2, 'membership', $3, 'member.invited', $4, $5, $5)
	`, uuid.NewString(), businessID, memberID, outboxPayload, now); err != nil {
		return nil, fmt.Errorf("insert member.invited outbox event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit invite member tx: %w", err)
	}

	return &MemberDetail{
		ID:         memberID,
		BusinessID: businessID,
		UserID:     targetUser.ID,
		Role:       role,
		Status:     "invited",
		User:       targetUser,
		CreatedAt:  now,
		UpdatedAt:  now,
	}, nil
}

// UpdateMember updates member role or status. Caller must be owner.
func (r *Repository) UpdateMember(ctx context.Context, businessID string, callerUserID string, memberID string, newRole, newStatus *string) (*MemberDetail, error) {
	_, callerRole, err := r.GetBusinessByID(ctx, businessID, callerUserID)
	if err != nil {
		return nil, err
	}
	if callerRole != "owner" {
		return nil, ErrUnauthorizedAction
	}

	// Fetch current target member
	var current MemberDetail
	fetchQuery := `
		SELECT m.id, m.business_id, m.user_id, m.role, m.status, m.created_at, m.updated_at,
		       u.id, u.email, u.full_name, u.status
		FROM memberships m
		INNER JOIN users u ON u.id = m.user_id
		WHERE m.id = $1 AND m.business_id = $2
	`
	err = r.pool.QueryRow(ctx, fetchQuery, memberID, businessID).Scan(
		&current.ID, &current.BusinessID, &current.UserID, &current.Role, &current.Status, &current.CreatedAt, &current.UpdatedAt,
		&current.User.ID, &current.User.Email, &current.User.FullName, &current.User.Status,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrMemberNotFound
		}
		return nil, fmt.Errorf("fetch member: %w", err)
	}

	if current.Role == "owner" && newRole != nil && *newRole != "owner" {
		return nil, errors.New("cannot change owner role; ownership transfer required")
	}

	roleToSet := current.Role
	if newRole != nil {
		roleToSet = *newRole
	}
	statusToSet := current.Status
	if newStatus != nil {
		statusToSet = *newStatus
	}

	now := time.Now().UTC()
	markAccepted := statusToSet == "active"
	updateQuery := `
		UPDATE memberships
		SET role = $3,
		    status = $4,
		    accepted_at = CASE WHEN $6 AND accepted_at IS NULL THEN $5 ELSE accepted_at END,
		    updated_at = $5
		WHERE id = $1 AND business_id = $2
	`
	_, err = r.pool.Exec(ctx, updateQuery, memberID, businessID, roleToSet, statusToSet, now, markAccepted)
	if err != nil {
		return nil, fmt.Errorf("update member: %w", err)
	}

	current.Role = roleToSet
	current.Status = statusToSet
	current.UpdatedAt = now
	return &current, nil
}

// RemoveMember removes a membership from the business. Caller must be owner.
func (r *Repository) RemoveMember(ctx context.Context, businessID string, callerUserID string, memberID string) error {
	_, callerRole, err := r.GetBusinessByID(ctx, businessID, callerUserID)
	if err != nil {
		return err
	}
	if callerRole != "owner" {
		return ErrUnauthorizedAction
	}

	var targetRole string
	checkQuery := `SELECT role FROM memberships WHERE id = $1 AND business_id = $2`
	err = r.pool.QueryRow(ctx, checkQuery, memberID, businessID).Scan(&targetRole)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrMemberNotFound
		}
		return fmt.Errorf("find member to remove: %w", err)
	}
	if targetRole == "owner" {
		return ErrCannotRemoveOwner
	}

	deleteQuery := `DELETE FROM memberships WHERE id = $1 AND business_id = $2`
	_, err = r.pool.Exec(ctx, deleteQuery, memberID, businessID)
	if err != nil {
		return fmt.Errorf("delete membership: %w", err)
	}
	return nil
}
