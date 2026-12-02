package service

import (
	"context"
	"errors"
	"strings"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// AuditServiceOptions configures the AuditService; the repositories are required.
type AuditServiceOptions struct {
	AuditRepository *repository.AuditRepository
	UserRepository  *repository.UserRepository
}

// AuditService shows the audit log: all of it to an admin, their own entries to a user, each with the
// name of who acted.
type AuditService struct {
	audit *repository.AuditRepository
	users *repository.UserRepository
}

// NewAuditService builds the service.
func NewAuditService(options *AuditServiceOptions) (*AuditService, error) {
	if options == nil || options.AuditRepository == nil || options.UserRepository == nil {
		return nil, errors.New("service: AuditServiceOptions needs the AuditRepository and the UserRepository")
	}
	return &AuditService{audit: options.AuditRepository, users: options.UserRepository}, nil
}

// List returns the newest entries the acting user may see.
func (s *AuditService) List(ctx context.Context) ([]model.AuditEntry, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	userID := who.UserID
	if who.Admin {
		userID = ""
	}
	entries, err := s.audit.List(ctx, userID)
	if err != nil {
		return nil, err
	}
	users, err := s.users.List(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for i := range users {
		names[users[i].ID] = displayOf(&users[i])
	}
	for i := range entries {
		name := names[entries[i].UserID]
		switch {
		case name == "":
			name = "someone"
		case strings.HasPrefix(entries[i].Actor, "apikey:"):
			name += " (API key)"
		}
		entries[i].ActorName = name
	}
	return entries, nil
}
