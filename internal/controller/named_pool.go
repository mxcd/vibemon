package controller

import (
	"context"

	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/api"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/service"
)

func (c *controllers) namedPools(ctx context.Context, _ *livewire.NoParameters) (*api.NamedPoolsItem, error) {
	open, err := c.named.Open(ctx)
	if err != nil {
		return nil, responseError(err)
	}
	return &api.NamedPoolsItem{Pooled: open.Pooled, Items: mapItems(open.Pools, toNamedPoolItem)}, nil
}

func (c *controllers) namedPoolSettings(ctx context.Context, _ *livewire.NoParameters) (*api.NamedPoolSettingsItem, error) {
	settings, err := c.named.Settings(ctx)
	if err != nil {
		return nil, responseError(err)
	}
	return &api.NamedPoolSettingsItem{Pools: mapItems(settings.Pools, toNamedPoolSettingItem),
		Accounts: mapItems(settings.Accounts, func(filing model.PoolFiling) api.NamedPoolAccountItem {
			return api.NamedPoolAccountItem{ID: filing.ID, Kind: filing.Kind, Name: filing.Name}
		}),
		Keys: mapItems(settings.Keys, func(pooled model.PooledKey) api.NamedPoolKeyItem {
			return api.NamedPoolKeyItem{ID: pooled.Key.ID, Name: pooled.Key.Name, Prefix: service.APIKeyPrefix + pooled.Key.ID[:8], User: pooled.User,
				Pools: orEmpty(pooled.Key.Pools)}
		})}, nil
}

func (c *controllers) createNamedPool(ctx context.Context, _ *livewire.NoParameters, body *api.CreateNamedPoolRequest) (*api.NamedPoolSettingItem, error) {
	return namedPoolAnswer(c.named.Create(ctx, body.Name, body.Title))
}

func (c *controllers) renameNamedPool(ctx context.Context, parameters *api.NamedPoolParameters, body *api.NamedPoolTitleRequest) (*api.NamedPoolSettingItem, error) {
	return namedPoolAnswer(c.named.Rename(ctx, parameters.ID, body.Title))
}

func (c *controllers) deleteNamedPool(ctx context.Context, parameters *api.NamedPoolParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.named.Delete(ctx, parameters.ID))
}

func (c *controllers) addNamedPoolAccount(ctx context.Context, parameters *api.NamedPoolAccountParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.named.AddAccount(ctx, parameters.ID, parameters.AccountID))
}

func (c *controllers) removeNamedPoolAccount(ctx context.Context, parameters *api.NamedPoolAccountParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.named.RemoveAccount(ctx, parameters.ID, parameters.AccountID))
}

func (c *controllers) addNamedPoolKey(ctx context.Context, parameters *api.NamedPoolKeyParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.named.AddKey(ctx, parameters.ID, parameters.KeyID))
}

func (c *controllers) removeNamedPoolKey(ctx context.Context, parameters *api.NamedPoolKeyParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.named.RemoveKey(ctx, parameters.ID, parameters.KeyID))
}

func namedPoolAnswer(state *model.NamedPoolState, err error) (*api.NamedPoolSettingItem, error) {
	if err != nil {
		return nil, responseError(err)
	}
	return new(toNamedPoolSettingItem(*state)), nil
}

func toNamedPoolKindItem(count model.PoolKindCount) api.NamedPoolKindItem {
	return api.NamedPoolKindItem{Kind: count.Kind, Accounts: count.Accounts, Ready: count.Ready}
}

func toNamedPoolItem(state model.NamedPoolState) api.NamedPoolItem {
	return api.NamedPoolItem{Name: state.Pool.Name, Title: state.Pool.Title, Kinds: mapItems(state.Kinds, toNamedPoolKindItem)}
}

func toNamedPoolSettingItem(state model.NamedPoolState) api.NamedPoolSettingItem {
	return api.NamedPoolSettingItem{ID: state.Pool.ID, Name: state.Pool.Name, Title: state.Pool.Title, Kinds: mapItems(state.Kinds, toNamedPoolKindItem),
		Accounts: orEmpty(state.Accounts), Keys: orEmpty(state.Keys)}
}
