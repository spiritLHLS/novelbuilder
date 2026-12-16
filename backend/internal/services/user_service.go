package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/novelbuilder/backend/internal/database"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/sessions"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type UserService struct {
	db     *database.DB
	orm    *gorm.DB
	logger *zap.Logger
}

var (
	ErrInvalidUserInput  = errors.New("invalid user input")
	ErrUserAlreadyExists = errors.New("user already exists")
	ErrLastActiveAdmin   = errors.New("cannot remove the last active admin")
	adminMutationMu      sync.Mutex
)

func invalidUserInput(format string, args ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalidUserInput, fmt.Sprintf(format, args...))
}

func invalidUserInputCause(err error) error {
	return fmt.Errorf("%w: %w", ErrInvalidUserInput, err)
}

func runAdminMutation(operation func() error) error {
	adminMutationMu.Lock()
	defer adminMutationMu.Unlock()
	return operation()
}

func NewUserService(db *database.DB, orm *gorm.DB, logger *zap.Logger) *UserService {
	return &UserService{db: db, orm: orm, logger: logger}
}

func normalizeUserRole(role, fallback string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(role))
	if normalized == "" {
		return fallback, nil
	}
	switch normalized {
	case models.UserRoleAdmin:
		return models.UserRoleAdmin, nil
	case models.UserRoleUser:
		return models.UserRoleUser, nil
	}
	return "", invalidUserInput("role must be %q or %q", models.UserRoleAdmin, models.UserRoleUser)
}

func normalizeUserStatus(status, fallback string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(status))
	if normalized == "" {
		return fallback, nil
	}
	switch normalized {
	case models.UserStatusDisabled:
		return models.UserStatusDisabled, nil
	case models.UserStatusActive:
		return models.UserStatusActive, nil
	}
	return "", invalidUserInput("status must be %q or %q", models.UserStatusActive, models.UserStatusDisabled)
}

func hashPassword(password string) (string, error) {
	if utf8.RuneCountInString(password) < 8 {
		return "", invalidUserInput("password must be at least 8 characters")
	}
	if len(password) > 72 {
		return "", invalidUserInput("password must be at most 72 bytes")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}

func userSchemaToModel(row database.UserSchema) models.User {
	modelPolicy := "{}"
	if len(row.ModelPolicy) > 0 {
		modelPolicy = string(row.ModelPolicy)
	}
	var createdAt, updatedAt time.Time
	if row.CreatedAt != nil {
		createdAt = *row.CreatedAt
	}
	if row.UpdatedAt != nil {
		updatedAt = *row.UpdatedAt
	}
	return models.User{
		ID:             row.ID,
		Username:       row.Username,
		DisplayName:    row.DisplayName,
		Role:           row.Role,
		Status:         row.Status,
		ModelPolicy:    modelPolicy,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
		SessionVersion: row.SessionVersion,
	}
}

func (s *UserService) BootstrapAdmin(ctx context.Context, username, password string, resetPassword bool) (*models.User, bool, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		username = "admin"
	}
	now := time.Now()

	var row database.UserSchema
	err := s.orm.WithContext(ctx).First(&row, "username = ?", username).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		passwordHash, err := hashPassword(password)
		if err != nil {
			return nil, false, err
		}
		row = database.UserSchema{
			ID:           uuid.New().String(),
			Username:     username,
			PasswordHash: passwordHash,
			DisplayName:  username,
			Role:         models.UserRoleAdmin,
			Status:       models.UserStatusActive,
			ModelPolicy:  database.JSONB(`{"scope":"all"}`),
			CreatedAt:    &now,
			UpdatedAt:    &now,
		}
		if err := s.orm.WithContext(ctx).Create(&row).Error; err != nil {
			return nil, false, fmt.Errorf("create bootstrap admin: %w", err)
		}
		user := userSchemaToModel(row)
		return &user, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load bootstrap admin: %w", err)
	}
	updates := map[string]interface{}{
		"role":       models.UserRoleAdmin,
		"status":     models.UserStatusActive,
		"updated_at": now,
	}
	securityChanged := row.Role != models.UserRoleAdmin || row.Status != models.UserStatusActive
	// Reusing the configured bootstrap password on restart must not revoke
	// otherwise valid Redis sessions. A real reset still advances the fence.
	if resetPassword && bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(password)) != nil {
		passwordHash, err := hashPassword(password)
		if err != nil {
			return nil, false, err
		}
		updates["password_hash"] = passwordHash
		row.PasswordHash = passwordHash
		securityChanged = true
	}
	if securityChanged {
		updates["session_version"] = gorm.Expr("session_version + 1")
		row.SessionVersion++
	}
	if row.DisplayName == "" {
		updates["display_name"] = username
	}
	if err := s.orm.WithContext(ctx).Model(&database.UserSchema{}).Where("id = ?", row.ID).Updates(updates).Error; err != nil {
		return nil, false, fmt.Errorf("update bootstrap admin: %w", err)
	}
	row.Role = models.UserRoleAdmin
	row.Status = models.UserStatusActive
	row.UpdatedAt = &now
	if row.DisplayName == "" {
		row.DisplayName = username
	}
	user := userSchemaToModel(row)
	return &user, false, nil
}

func (s *UserService) Authenticate(ctx context.Context, username, password string) (*models.User, error) {
	username = strings.TrimSpace(username)
	var row database.UserSchema
	err := s.orm.WithContext(ctx).First(&row, "username = ?", username).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load user: %w", err)
	}
	if row.Status != models.UserStatusActive {
		return nil, nil
	}
	if err := bcrypt.CompareHashAndPassword([]byte(row.PasswordHash), []byte(password)); err != nil {
		return nil, nil
	}
	user := userSchemaToModel(row)
	return &user, nil
}

// ValidateSession resolves authorization against the current account instead
// of trusting a role cached at login. Old pre-fence sessions expire on upgrade.
func (s *UserService) ValidateSession(ctx context.Context, session models.UserSession) (models.UserSession, error) {
	if session.SessionVersion < 1 {
		return models.UserSession{}, sessions.ErrNotFound
	}
	var row database.UserSchema
	err := s.orm.WithContext(ctx).Select("id", "username", "role", "status", "session_version").
		First(&row, "id = ?", session.UserID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return models.UserSession{}, sessions.ErrNotFound
	}
	if err != nil {
		return models.UserSession{}, fmt.Errorf("validate session account: %w", err)
	}
	if row.Status != models.UserStatusActive || row.SessionVersion != session.SessionVersion ||
		(row.Role != models.UserRoleAdmin && row.Role != models.UserRoleUser) {
		return models.UserSession{}, sessions.ErrNotFound
	}
	return models.UserSession{
		UserID: row.ID, Username: row.Username, Role: row.Role, SessionVersion: row.SessionVersion,
	}, nil
}

func (s *UserService) List(ctx context.Context) ([]models.User, error) {
	var rows []database.UserSchema
	if err := s.orm.WithContext(ctx).Order("created_at ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	users := make([]models.User, 0, len(rows))
	for _, row := range rows {
		users = append(users, userSchemaToModel(row))
	}
	return users, nil
}

func (s *UserService) Get(ctx context.Context, id string) (*models.User, error) {
	var row database.UserSchema
	err := s.orm.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get user: %w", err)
	}
	user := userSchemaToModel(row)
	return &user, nil
}

func (s *UserService) Create(ctx context.Context, req models.CreateUserRequest) (*models.User, error) {
	username := strings.TrimSpace(req.Username)
	if username == "" {
		return nil, invalidUserInput("username is required")
	}
	if utf8.RuneCountInString(username) > 120 {
		return nil, invalidUserInput("username must be at most 120 characters")
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if utf8.RuneCountInString(displayName) > 120 {
		return nil, invalidUserInput("display_name must be at most 120 characters")
	}
	role, err := normalizeUserRole(req.Role, models.UserRoleUser)
	if err != nil {
		return nil, err
	}
	status, err := normalizeUserStatus(req.Status, models.UserStatusActive)
	if err != nil {
		return nil, err
	}
	modelPolicy, err := normalizeModelPolicy(req.ModelPolicy)
	if err != nil {
		return nil, invalidUserInputCause(err)
	}
	passwordHash, err := hashPassword(req.Password)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	row := database.UserSchema{
		ID:           uuid.New().String(),
		Username:     username,
		PasswordHash: passwordHash,
		DisplayName:  displayName,
		Role:         role,
		Status:       status,
		ModelPolicy:  database.JSONB(modelPolicy),
		CreatedAt:    &now,
		UpdatedAt:    &now,
	}
	if row.DisplayName == "" {
		row.DisplayName = username
	}
	if err := s.orm.WithContext(ctx).Create(&row).Error; err != nil {
		if isDuplicateUserError(err) {
			return nil, fmt.Errorf("%w: username %q is already in use", ErrUserAlreadyExists, username)
		}
		return nil, fmt.Errorf("create user: %w", err)
	}
	user := userSchemaToModel(row)
	return &user, nil
}

func (s *UserService) Update(ctx context.Context, id string, req models.UpdateUserRequest) (*models.User, error) {
	updates := map[string]interface{}{"updated_at": time.Now()}
	if strings.TrimSpace(req.Password) != "" {
		hash, err := hashPassword(req.Password)
		if err != nil {
			return nil, err
		}
		updates["password_hash"] = hash
		updates["session_version"] = gorm.Expr("session_version + 1")
	}
	if strings.TrimSpace(req.DisplayName) != "" {
		displayName := strings.TrimSpace(req.DisplayName)
		if utf8.RuneCountInString(displayName) > 120 {
			return nil, invalidUserInput("display_name must be at most 120 characters")
		}
		updates["display_name"] = displayName
	}
	changesAdminState := false
	if strings.TrimSpace(req.Role) != "" {
		role, err := normalizeUserRole(req.Role, "")
		if err != nil {
			return nil, err
		}
		updates["role"] = role
		changesAdminState = true
	}
	if strings.TrimSpace(req.Status) != "" {
		status, err := normalizeUserStatus(req.Status, "")
		if err != nil {
			return nil, err
		}
		updates["status"] = status
		changesAdminState = true
	}
	if strings.TrimSpace(req.ModelPolicy) != "" {
		modelPolicy, err := normalizeModelPolicy(req.ModelPolicy)
		if err != nil {
			return nil, invalidUserInputCause(err)
		}
		updates["model_policy"] = database.JSONB(modelPolicy)
	}

	if changesAdminState {
		err := runAdminMutation(func() error {
			return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				target, activeAdmins, found, err := lockAdminMutationRows(tx, id)
				if err != nil {
					return err
				}
				if !found {
					return nil
				}
				nextRole := target.Role
				if role, ok := updates["role"].(string); ok {
					nextRole = role
				}
				nextStatus := target.Status
				if status, ok := updates["status"].(string); ok {
					nextStatus = status
				}
				wasActiveAdmin := target.Role == models.UserRoleAdmin && target.Status == models.UserStatusActive
				willBeActiveAdmin := nextRole == models.UserRoleAdmin && nextStatus == models.UserStatusActive
				if wasActiveAdmin && !willBeActiveAdmin && activeAdmins <= 1 {
					return ErrLastActiveAdmin
				}
				if nextRole != target.Role || nextStatus != target.Status {
					updates["session_version"] = gorm.Expr("session_version + 1")
				}
				return tx.Model(&database.UserSchema{}).Where("id = ?", id).Updates(updates).Error
			})
		})
		if err != nil {
			return nil, err
		}
	} else if result := s.orm.WithContext(ctx).Model(&database.UserSchema{}).Where("id = ?", id).Updates(updates); result.Error != nil {
		return nil, fmt.Errorf("update user: %w", result.Error)
	} else if result.RowsAffected == 0 {
		return nil, nil
	}
	user, err := s.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("update user: %w", err)
	}
	return user, nil
}

func isDuplicateUserError(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unique constraint failed: users.username") ||
		strings.Contains(message, "duplicate key value violates unique constraint") ||
		strings.Contains(message, "violates unique constraint")
}

type adminMutationRow struct {
	ID     string
	Role   string
	Status string
}

func lockAdminMutationRows(tx *gorm.DB, targetID string) (adminMutationRow, int, bool, error) {
	var rows []adminMutationRow
	query := tx.Model(&database.UserSchema{}).
		Select("id", "role", "status").
		Where("(role = ? AND status = ?) OR id = ?", models.UserRoleAdmin, models.UserStatusActive, targetID).
		Order("id ASC")
	if tx.Dialector.Name() == "postgres" {
		query = query.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := query.Scan(&rows).Error; err != nil {
		return adminMutationRow{}, 0, false, fmt.Errorf("lock active admins: %w", err)
	}
	var target adminMutationRow
	found := false
	activeAdmins := 0
	for _, row := range rows {
		if row.Role == models.UserRoleAdmin && row.Status == models.UserStatusActive {
			activeAdmins++
		}
		if row.ID == targetID {
			target = row
			found = true
		}
	}
	return target, activeAdmins, found, nil
}

func (s *UserService) Delete(ctx context.Context, id string) error {
	return runAdminMutation(func() error {
		return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			row, activeAdmins, found, err := lockAdminMutationRows(tx, id)
			if err != nil {
				return err
			}
			if !found {
				return nil
			}
			if row.Role == models.UserRoleAdmin && row.Status == models.UserStatusActive && activeAdmins <= 1 {
				return ErrLastActiveAdmin
			}
			if err := tx.Delete(&database.UserSchema{}, "id = ?", id).Error; err != nil {
				return fmt.Errorf("delete user: %w", err)
			}
			return nil
		})
	})
}
