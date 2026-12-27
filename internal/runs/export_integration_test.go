//go:build integration

package runs

import (
	"context"

	"github.com/google/uuid"

	"github.com/stackorder/stackorder/internal/store"
)

func (s *Service) RenderPolicyCheck(ctx context.Context, run store.Run, repo store.Repo, stackID uuid.UUID, check string) error {
	return s.renderPolicyCheck(ctx, run, repo, stackID, check)
}
