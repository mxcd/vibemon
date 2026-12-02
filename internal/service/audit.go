package service

import (
	"context"
	"errors"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// AuditServiceOptions configures the AuditService; the repository is required.
type AuditServiceOptions struct {
	AuditRepository *repository.AuditRepository
}

// AuditService shows the audit log: all of it to an admin, their own entries to a user.
type AuditService struct {
	audit *repository.AuditRepository
}

// NewAuditService builds the service.
func NewAuditService(options *AuditServiceOptions) (*AuditService, error) {
	if options == nil || options.AuditRepository == nil {
		return nil, errors.New("service: AuditServiceOptions needs the AuditRepository")
	}
	return &AuditService{audit: options.AuditRepository}, nil
}

// List returns the newest entries the acting user may see.
func (s *AuditService) List(ctx context.Context) ([]model.AuditEntry, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	if who.Admin {
		return s.audit.List(ctx, "")
	}
	return s.audit.List(ctx, who.UserID)
}
