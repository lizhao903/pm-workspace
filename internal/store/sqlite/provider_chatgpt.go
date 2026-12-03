// powered by dsh - https://github.com/deepseek-ai/deepseek-harness

package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lizhao903/pm-workspace/internal/domain"
	"github.com/lizhao903/pm-workspace/internal/vault"
)

func (s *Store) sealChatGPT(ctx context.Context, id, credentials string) (*vault.Secret, error) {
	if s.keys == nil {
		return nil, errNoVault
	}
	return s.keys.Create(ctx, providerSecretName(id), vault.ChatGPTKind, credentials)
}

func (s *Store) CreateChatGPTProvider(ctx context.Context, name, account, credentials string, result *domain.ProviderLastTest) (*domain.AgentProvider, error) {
	p := &domain.AgentProvider{
		Name: name, Kind: domain.ProviderChatGPT, Enabled: true,
		OAuthAccount: account, OAuthConnected: result != nil,
	}
	if result != nil && len(result.Models) > 0 {
		p.Model = result.Models[0]
	}
	return s.createProvider(ctx, p, "", credentials, result)
}

// ChatGPTCredentials returns a vault revision for compare-and-swap updates.
func (s *Store) ChatGPTCredentials(ctx context.Context, id string) (string, string, error) {
	var secretID string
	err := s.db.R.QueryRowContext(ctx,
		`SELECT api_key_secret_id FROM agent_providers WHERE id=? AND kind=?`, id, domain.ProviderChatGPT).Scan(&secretID)
	if noRows(err) {
		return "", "", notFound("ChatGPT provider")
	}
	if err != nil || secretID == "" {
		return "", secretID, err
	}
	if s.keys == nil {
		return "", "", errNoVault
	}
	value, err := s.keys.Resolve(ctx, secretID)
	if errors.Is(err, domain.ErrNotFound) {
		return "", secretID, nil
	}
	return value, secretID, err
}

// ReplaceChatGPTCredentials commits the token pair and its connection state together.
func (s *Store) ReplaceChatGPTCredentials(ctx context.Context, id, revision, account, credentials string, connected bool, result *domain.ProviderLastTest) error {
	secret, err := s.sealChatGPT(ctx, id, credentials)
	if err != nil {
		return err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		provider, err := getProviderTx(ctx, tx, id)
		if err != nil {
			return err
		}
		var test any
		model := provider.Model
		switch {
		case result != nil:
			if len(result.Models) > 0 && !slices.Contains(result.Models, model) {
				model = result.Models[0]
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				return err
			}
			test = string(encoded)
		case connected && provider.LastTest != nil:
			encoded, err := json.Marshal(provider.LastTest)
			if err != nil {
				return err
			}
			test = string(encoded)
		}
		res, err := tx.ExecContext(ctx, `UPDATE agent_providers SET api_key_secret_id=?,
			oauth_account=?, oauth_connected=?, model=?, last_test=?, updated_at=?
			WHERE id=? AND kind=? AND api_key_secret_id=?`, secret.ID, account, boolInt(connected),
			model, test, nowStr(), id, domain.ProviderChatGPT, revision)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return domain.ErrConflict
		}
		return nil
	})
	if err != nil {
		s.dropProviderSecret(context.WithoutCancel(ctx), secret.ID)
		return err
	}
	s.dropProviderSecret(context.WithoutCancel(ctx), revision)
	return nil
}
