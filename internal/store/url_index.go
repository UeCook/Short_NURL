package store

import "sort"

type urlIndex map[string][]string

func indexableURL(entry map[string]any) (string, bool) {
	url, urlOK := FieldString(entry, "url")
	_, linkOK := FieldString(entry, "lurl")
	if !urlOK || !linkOK {
		return "", false
	}
	return url, true
}

func newURLIndex(data Data) *urlIndex {
	index := urlIndex{}
	for code, item := range data {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		url, ok := indexableURL(entry)
		if !ok {
			continue
		}
		index[url] = append(index[url], code)
	}
	for _, codes := range index {
		sort.Strings(codes)
	}
	return &index
}

func (index urlIndex) clone() urlIndex {
	result := urlIndex{}
	for url, codes := range index {
		result[url] = append([]string(nil), codes...)
	}
	return result
}

func (index urlIndex) add(url, code string) {
	codes := index[url]
	position := sort.SearchStrings(codes, code)
	if position < len(codes) && codes[position] == code {
		return
	}
	codes = append(codes, "")
	copy(codes[position+1:], codes[position:])
	codes[position] = code
	index[url] = codes
}

func (index urlIndex) remove(url, code string) {
	codes := index[url]
	position := sort.SearchStrings(codes, code)
	if position >= len(codes) || codes[position] != code {
		return
	}
	codes = append(codes[:position], codes[position+1:]...)
	if len(codes) == 0 {
		delete(index, url)
		return
	}
	index[url] = codes
}

func (index urlIndex) lookup(url string) (string, bool) {
	if index == nil {
		return "", false
	}
	codes := index[url]
	if len(codes) == 0 {
		return "", false
	}
	return codes[0], true
}

func (index urlIndex) all(url string) []string {
	if index == nil {
		return nil
	}
	return index[url]
}
