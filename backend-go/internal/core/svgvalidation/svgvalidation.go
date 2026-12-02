package svgvalidation

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	// MaxSVGNodes caps parsed XML nodes in SVG files, matching backend/app/core/svg_validation.py.
	MaxSVGNodes        = 200_000
	svgCacheMaxEntries = 64
	svgNamespace       = "http://www.w3.org/2000/svg"
)

// ErrInvalidSVG indicates static SVG validation failure (malformed XML, active/external content, or dimension violation).
var ErrInvalidSVG = errors.New("Invalid or unsafe SVG image")

// ErrSVGExceedsBytes indicates the raw SVG byte slice exceeds MAX_FILE_SIZE_MB.
var ErrSVGExceedsBytes = errors.New("SVG exceeds byte limit")

var (
	forbiddenTags = map[string]bool{
		"script":           true,
		"foreignobject":    true,
		"image":            true,
		"animate":          true,
		"animatetransform": true,
		"animatemotion":    true,
		"set":              true,
		"audio":            true,
		"video":            true,
	}
	unsafeCSSRe    = regexp.MustCompile(`(?i)@import|@font-face|\\`)
	dimensionRe    = regexp.MustCompile(`^([\d.+eE-]+)(?:px)?$`)
	viewBoxSplitRe = regexp.MustCompile(`[\s,]+`)
)

type svgCacheKey struct {
	length    int
	sha256    [32]byte
	maxPixels int64
}

type svgCacheValue struct {
	valid bool
	w     int
	h     int
}

type svgCacheEntry struct {
	key svgCacheKey
	val svgCacheValue
}

// Validator validates SVG bytes with a bounded 64-entry LRU cache.
type Validator struct {
	mu    sync.Mutex
	items map[svgCacheKey]*list.Element
	lru   *list.List
}

// NewValidator constructs an SVG Validator with its own bounded LRU cache.
func NewValidator() *Validator {
	return &Validator{
		items: make(map[svgCacheKey]*list.Element, svgCacheMaxEntries),
		lru:   list.New(),
	}
}

func (v *Validator) lookup(key svgCacheKey) (svgCacheValue, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if elem, ok := v.items[key]; ok {
		v.lru.MoveToFront(elem)
		return elem.Value.(svgCacheEntry).val, true
	}
	return svgCacheValue{}, false
}

func (v *Validator) store(key svgCacheKey, val svgCacheValue) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if elem, ok := v.items[key]; ok {
		elem.Value = svgCacheEntry{key: key, val: val}
		v.lru.MoveToFront(elem)
		return
	}
	elem := v.lru.PushFront(svgCacheEntry{key: key, val: val})
	v.items[key] = elem
	if v.lru.Len() > svgCacheMaxEntries {
		back := v.lru.Back()
		if back != nil {
			v.lru.Remove(back)
			delete(v.items, back.Value.(svgCacheEntry).key)
		}
	}
}

// ValidateSVGBytes validates static SVG XML/CSS bounds and returns rounded (width, height).
func (v *Validator) ValidateSVGBytes(data []byte, maxFileBytes int, maxPixels int64) (int, int, error) {
	if maxFileBytes > 0 && len(data) > maxFileBytes {
		return 0, 0, ErrSVGExceedsBytes
	}
	key := svgCacheKey{
		length:    len(data),
		sha256:    sha256.Sum256(data),
		maxPixels: maxPixels,
	}
	if v != nil {
		if cached, ok := v.lookup(key); ok {
			if !cached.valid {
				return 0, 0, ErrInvalidSVG
			}
			return cached.w, cached.h, nil
		}
	}

	w, h, err := parseSVGUncached(data, maxPixels)
	if err != nil {
		if v != nil {
			v.store(key, svgCacheValue{valid: false})
		}
		return 0, 0, ErrInvalidSVG
	}
	if v != nil {
		v.store(key, svgCacheValue{valid: true, w: w, h: h})
	}
	return w, h, nil
}

// ValidateSVGBytes validates static SVG XML/CSS bounds without persistent cache.
func ValidateSVGBytes(data []byte, maxFileBytes int, maxPixels int64) (int, int, error) {
	if maxFileBytes > 0 && len(data) > maxFileBytes {
		return 0, 0, ErrSVGExceedsBytes
	}
	return parseSVGUncached(data, maxPixels)
}

func parseSVGUncached(data []byte, maxPixels int64) (int, int, error) {
	if len(data) == 0 {
		return 0, 0, ErrInvalidSVG
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = map[string]string{}

	var (
		seenRoot     bool
		nodeCount    int
		rootWidthRaw string
		rootHeight   string
		rootViewBox  string
	)

	type textAcc struct {
		attrValues []string
		charBuf    strings.Builder
	}
	var stack []textAcc

	checkCombined := func(acc textAcc) error {
		attrText := strings.Join(acc.attrValues, " ")
		nodeText := acc.charBuf.String()
		var combined string
		if attrText != "" && nodeText != "" {
			combined = attrText + " " + nodeText
		} else if attrText != "" {
			combined = attrText
		} else {
			combined = nodeText
		}
		if unsafeCSSRe.MatchString(combined) {
			return fmt.Errorf("unsafe SVG CSS")
		}
		if hasDisallowedExternalURL(combined) {
			return fmt.Errorf("external SVG URL")
		}
		return nil
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, 0, fmt.Errorf("%w: %v", ErrInvalidSVG, err)
		}

		switch t := tok.(type) {
		case xml.Directive:
			// Reject <!DOCTYPE ...>, <!ENTITY ...>, etc., matching defusedxml forbid_dtd/forbid_entities/forbid_external.
			upper := strings.ToUpper(strings.TrimSpace(string(t)))
			if strings.HasPrefix(upper, "DOCTYPE") || strings.HasPrefix(upper, "ENTITY") || strings.HasPrefix(upper, "ELEMENT") || strings.HasPrefix(upper, "ATTLIST") || strings.HasPrefix(upper, "NOTATION") {
				return 0, 0, ErrInvalidSVG
			}
		case xml.StartElement:
			nodeCount++
			if nodeCount > MaxSVGNodes {
				return 0, 0, ErrInvalidSVG
			}
			localLower := strings.ToLower(t.Name.Local)
			if !seenRoot {
				seenRoot = true
				if localLower != "svg" || (t.Name.Space != "" && t.Name.Space != svgNamespace) {
					return 0, 0, ErrInvalidSVG
				}
			}
			if forbiddenTags[localLower] {
				return 0, 0, ErrInvalidSVG
			}
			attrs := make([]string, 0, len(t.Attr))
			for _, attr := range t.Attr {
				attrName := strings.ToLower(attr.Name.Local)
				if strings.HasPrefix(attrName, "on") {
					return 0, 0, ErrInvalidSVG
				}
				if (attrName == "href" || attrName == "src") && !strings.HasPrefix(strings.TrimSpace(attr.Value), "#") {
					return 0, 0, ErrInvalidSVG
				}
				attrs = append(attrs, attr.Value)
				if nodeCount == 1 {
					switch attr.Name.Local {
					case "width":
						rootWidthRaw = attr.Value
					case "height":
						rootHeight = attr.Value
					case "viewBox":
						rootViewBox = attr.Value
					}
				}
			}
			stack = append(stack, textAcc{attrValues: attrs})
		case xml.CharData:
			if len(stack) > 0 {
				// Collect leading/direct text of current element (ElementTree node.text captures text before first child,
				// but checking all character data inside non-empty text nodes is equally strict or stricter for active CSS/URLs).
				stack[len(stack)-1].charBuf.Write(t)
			}
		case xml.EndElement:
			if len(stack) == 0 {
				return 0, 0, ErrInvalidSVG
			}
			acc := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if err := checkCombined(acc); err != nil {
				return 0, 0, ErrInvalidSVG
			}
		}
	}

	if !seenRoot {
		return 0, 0, ErrInvalidSVG
	}

	var view []float64
	if trimmedVB := strings.TrimSpace(rootViewBox); trimmedVB != "" {
		parts := viewBoxSplitRe.Split(trimmedVB, -1)
		for _, p := range parts {
			if p == "" {
				continue
			}
			f, err := strconv.ParseFloat(p, 64)
			if err != nil {
				return 0, 0, ErrInvalidSVG
			}
			view = append(view, f)
		}
	}

	dim := func(raw string, idx int) float64 {
		if m := dimensionRe.FindStringSubmatch(raw); len(m) == 2 {
			f, err := strconv.ParseFloat(m[1], 64)
			if err == nil {
				return f
			}
		}
		if len(view) == 4 {
			return view[idx]
		}
		return 0
	}

	w := dim(rootWidthRaw, 2)
	h := dim(rootHeight, 3)
	if math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 ||
		math.IsNaN(h) || math.IsInf(h, 0) || h <= 0 ||
		w*h > float64(maxPixels) {
		return 0, 0, ErrInvalidSVG
	}
	wPx := int(math.Ceil(w))
	hPx := int(math.Ceil(h))
	limitSide := int64(math.MaxInt32)
	if maxPixels < limitSide {
		limitSide = maxPixels
	}
	if int64(max(wPx, hPx)) > limitSide || int64(wPx)*int64(hPx) > maxPixels {
		return 0, 0, ErrInvalidSVG
	}
	return wPx, hPx, nil
}

// hasDisallowedExternalURL matches Python's _EXTERNAL_URL_RE: r"url\s*\((?!\s*(?:['\"]\s*)?#[^()]*\))" (case-insensitive)
// in linear time without regex backtracking.
func hasDisallowedExternalURL(text string) bool {
	lower := strings.ToLower(text)
	n := len(lower)
	i := 0
	for i < n {
		idx := strings.Index(lower[i:], "url")
		if idx < 0 {
			return false
		}
		j := i + idx + 3
		for j < n && isASCIISpace(lower[j]) {
			j++
		}
		if j < n && lower[j] == '(' {
			k := j + 1
			for k < n && isASCIISpace(lower[k]) {
				k++
			}
			if k < n && (lower[k] == '\'' || lower[k] == '"') {
				k++
				for k < n && isASCIISpace(lower[k]) {
					k++
				}
			}
			if k >= n || lower[k] != '#' {
				return true
			}
			k++
			foundClose := false
			for k < n {
				if lower[k] == '(' {
					return true
				}
				if lower[k] == ')' {
					foundClose = true
					break
				}
				k++
			}
			if !foundClose {
				return true
			}
			i = k + 1
			continue
		}
		i = i + idx + 3
	}
	return false
}

func isASCIISpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v'
}

// ReadFileMax reads at most limit bytes or returns os.ErrInvalid if exceeded.
func ReadFileMax(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrSVGExceedsBytes
	}
	return data, nil
}
