package onepassword

import (
	"fmt"
	"strings"

	connectonepassword "github.com/1Password/connect-sdk-go/onepassword"
)

// getConnectItemSecrets reads all labeled fields of a vault item, or of one section of it.
// Connect accepts vault and item names or IDs. The notes field is skipped.
func (p *Provider) getConnectItemSecrets(ref *OPItemPath) (map[string]string, error) {
	item, err := p.connectClient.GetItem(ref.Item, ref.Vault)
	if err != nil {
		if isDeterministicConnectLookupError(err) {
			return nil, notRetryable(err)
		}

		return nil, err
	}

	if item == nil {
		return nil, notRetryable(fmt.Errorf("item %q not found in vault %q", ref.Item, ref.Vault))
	}

	var matchedSection itemSectionEntry

	if ref.Section != "" {
		matchedSection, err = findSectionByIDOrTitle(ref, collectConnectSections(item))
		if err != nil {
			return nil, err
		}
	}

	out := make(map[string]string, len(item.Fields))

	for _, field := range item.Fields {
		if field == nil || strings.TrimSpace(field.Label) == "" || field.Purpose == connectonepassword.FieldPurposeNotes {
			continue
		}

		if ref.Section != "" && !fieldMatchesConnectSection(field, matchedSection) {
			continue
		}

		if err = addBulkSecret(out, field.Label, field.Value); err != nil {
			return nil, err
		}
	}

	return out, nil
}

// isDeterministicConnectLookupError reports whether err comes from client-side title resolution in
// connect-sdk-go (0 or >1 matching vaults or items). Secret names in these errors can contain words
// such as "timeout" and must not trigger retries.
func isDeterministicConnectLookupError(err error) bool {
	msg := err.Error()

	return strings.HasPrefix(msg, "Found ") || strings.HasPrefix(msg, "Please provide either ")
}

// collectConnectSections merges sections from item.Sections and field.Section. Connect fields
// often hold only the section ID while item.Sections holds the label, or the other way around.
func collectConnectSections(item *connectonepassword.Item) []itemSectionEntry {
	sections := make([]itemSectionEntry, 0, len(item.Sections))
	indexByID := make(map[string]int, len(item.Sections))
	seenLabelOnly := make(map[string]struct{})

	add := func(s *connectonepassword.ItemSection) {
		if s == nil || (s.ID == "" && s.Label == "") {
			return
		}

		if s.ID != "" {
			if idx, exists := indexByID[s.ID]; exists {
				if sections[idx].title == "" && s.Label != "" {
					sections[idx].title = s.Label
				}

				return
			}

			indexByID[s.ID] = len(sections)
			sections = append(sections, itemSectionEntry{id: s.ID, title: s.Label})

			return
		}

		if _, exists := seenLabelOnly[s.Label]; exists {
			return
		}

		seenLabelOnly[s.Label] = struct{}{}
		sections = append(sections, itemSectionEntry{title: s.Label})
	}

	for _, section := range item.Sections {
		add(section)
	}

	for _, field := range item.Fields {
		if field != nil {
			add(field.Section)
		}
	}

	return sections
}

func fieldMatchesConnectSection(field *connectonepassword.ItemField, section itemSectionEntry) bool {
	if field.Section == nil {
		return false
	}

	if section.id != "" {
		return field.Section.ID == section.id
	}

	return field.Section.ID == "" && field.Section.Label == section.title
}
