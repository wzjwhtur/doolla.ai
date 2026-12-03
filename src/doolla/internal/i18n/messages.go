package i18n

import "strings"

// MessagesWithPrefix returns a detached catalog for an independently embedded
// interface, using short keys so its payload excludes unrelated translations.
func MessagesWithPrefix(locale, prefix string) map[string]string {
	catalog := catalogs[locale]
	if catalog == nil {
		catalog = catalogs[English]
	}
	messages := make(map[string]string)
	for key, value := range catalog {
		if short, ok := strings.CutPrefix(key, prefix); ok {
			messages[short] = value
		}
	}
	return messages
}
