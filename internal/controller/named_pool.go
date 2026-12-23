package controller

import (
	"context"
	"errors"

	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/api"
	"github.com/mxcd/vibemon/internal/model"
)

// The named pools are not wired yet: there are none, so no key is pooled, nothing is listed and no
// name is found, and none can be made.

func (c *controllers) namedPools(context.Context, *livewire.NoParameters) (*api.NamedPoolsItem, error) {
	return &api.NamedPoolsItem{Items: []api.NamedPoolItem{}}, nil
}

func (c *controllers) namedPoolSettings(context.Context, *livewire.NoParameters) (*api.NamedPoolSettingsItem, error) {
	return &api.NamedPoolSettingsItem{Pools: []api.NamedPoolSettingItem{}, Accounts: []api.NamedPoolAccountItem{}, Keys: []api.NamedPoolKeyItem{}}, nil
}

func (c *controllers) createNamedPool(context.Context, *livewire.NoParameters, *api.CreateNamedPoolRequest) (*api.NamedPoolSettingItem, error) {
	return nil, errors.New("named pools cannot be made yet")
}

func (c *controllers) renameNamedPool(context.Context, *api.NamedPoolParameters, *api.NamedPoolTitleRequest) (*api.NamedPoolSettingItem, error) {
	return nil, responseError(model.ErrNotFound)
}

func (c *controllers) deleteNamedPool(context.Context, *api.NamedPoolParameters, *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(model.ErrNotFound)
}

func (c *controllers) addNamedPoolAccount(context.Context, *api.NamedPoolMemberParameters, *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(model.ErrNotFound)
}

func (c *controllers) removeNamedPoolAccount(context.Context, *api.NamedPoolMemberParameters, *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(model.ErrNotFound)
}

func (c *controllers) addNamedPoolKey(context.Context, *api.NamedPoolMemberParameters, *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(model.ErrNotFound)
}

func (c *controllers) removeNamedPoolKey(context.Context, *api.NamedPoolMemberParameters, *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(model.ErrNotFound)
}
