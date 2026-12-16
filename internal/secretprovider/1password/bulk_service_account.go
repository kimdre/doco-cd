package onepassword

import (
	"context"
	"strings"

	opsdk "github.com/1password/onepassword-sdk-go"
)

// getServiceAccountEnvironmentSecrets reads all secrets of an Environment. The SDK rejects a name
// that matches more than one Environment. Concealed values are revealed.
func (p *Provider) getServiceAccountEnvironmentSecrets(ctx context.Context, environment string) (map[string]string, error) {
	secrets, err := withServiceAccountSession(ctx, p, func(client *serviceAccountClient) ([]opsdk.EnvironmentSecret, error) {
		return client.Environments().ListSecrets(ctx, environment, true)
	})
	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(secrets))

	for _, secret := range secrets {
		if err = addBulkSecret(out, secret.Name, secret.Value); err != nil {
			return nil, err
		}
	}

	return out, nil
}

// getServiceAccountItemSecrets reads all labeled fields of a vault item, or of one section of it.
func (p *Provider) getServiceAccountItemSecrets(ctx context.Context, ref *OPItemPath) (map[string]string, error) {
	item, err := withServiceAccountSession(ctx, p, func(client *serviceAccountClient) (opsdk.Item, error) {
		return getServiceAccountItem(ctx, client, ref)
	})
	if err != nil {
		return nil, err
	}

	var matchedSection itemSectionEntry

	if ref.Section != "" {
		sections := make([]itemSectionEntry, 0, len(item.Sections))
		for _, section := range item.Sections {
			sections = append(sections, itemSectionEntry{id: section.ID, title: section.Title})
		}

		matchedSection, err = findSectionByIDOrTitle(ref, sections)
		if err != nil {
			return nil, err
		}
	}

	out := make(map[string]string, len(item.Fields))

	for _, field := range item.Fields {
		if strings.TrimSpace(field.Title) == "" {
			continue
		}

		if ref.Section != "" && (field.SectionID == nil || *field.SectionID != matchedSection.id) {
			continue
		}

		if err = addBulkSecret(out, field.Title, field.Value); err != nil {
			return nil, err
		}
	}

	return out, nil
}

// getServiceAccountItem resolves vault and item names to IDs and loads the item.
// The SDK only loads items by ID. Archived items are ignored.
func getServiceAccountItem(ctx context.Context, client *serviceAccountClient, ref *OPItemPath) (opsdk.Item, error) {
	vaults, err := client.Vaults().List(ctx)
	if err != nil {
		return opsdk.Item{}, err
	}

	vaultID, err := findIDByIDOrTitle("vault", ref.Vault, vaults, func(v opsdk.VaultOverview) (string, string) {
		return v.ID, v.Title
	})
	if err != nil {
		return opsdk.Item{}, err
	}

	activeOnly := opsdk.NewItemListFilterTypeVariantByState(&opsdk.ItemListFilterByStateInner{Active: true})

	items, err := client.Items().List(ctx, vaultID, activeOnly)
	if err != nil {
		return opsdk.Item{}, err
	}

	itemID, err := findIDByIDOrTitle("item", ref.Item, items, func(i opsdk.ItemOverview) (string, string) {
		return i.ID, i.Title
	})
	if err != nil {
		return opsdk.Item{}, err
	}

	return client.Items().Get(ctx, vaultID, itemID)
}
