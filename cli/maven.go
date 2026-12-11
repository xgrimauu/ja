package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultMavenRepo = "https://repo1.maven.org/maven2"

type mavenCoord struct {
	Group    string
	Artifact string
	Version  string
}

func (c mavenCoord) GA() string { return c.Group + ":" + c.Artifact }
func (c mavenCoord) String() string {
	return c.Group + ":" + c.Artifact + ":" + c.Version
}

func (c mavenCoord) relPath(ext string) string {
	g := strings.ReplaceAll(c.Group, ".", "/")
	return fmt.Sprintf("%s/%s/%s/%s-%s.%s", g, c.Artifact, c.Version, c.Artifact, c.Version, ext)
}

func parseMavenCoord(s string) (mavenCoord, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "maven:")
	parts := strings.Split(s, ":")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return mavenCoord{}, fmt.Errorf("invalid maven coordinate %q (expected group:artifact:version)", s)
	}
	return mavenCoord{Group: parts[0], Artifact: parts[1], Version: parts[2]}, nil
}

func mavenRepoURL() string {
	if env := strings.TrimSpace(os.Getenv("JA_MAVEN_REPO")); env != "" {
		return strings.TrimRight(env, "/")
	}
	return defaultMavenRepo
}

type pomProject struct {
	Parent     *pomParent `xml:"parent"`
	GroupID    string     `xml:"groupId"`
	ArtifactID string     `xml:"artifactId"`
	Version    string     `xml:"version"`
	Packaging  string     `xml:"packaging"`
	Properties pomProps   `xml:"properties"`
	DepMgmt    pomDepMgmt `xml:"dependencyManagement"`
	Deps       []pomDep   `xml:"dependencies>dependency"`
}

type pomParent struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
}

type pomProps struct {
	Values map[string]string
}

func (p *pomProps) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	p.Values = make(map[string]string)
	for {
		tok, err := d.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			var val string
			if err := d.DecodeElement(&val, &t); err != nil {
				return err
			}
			p.Values[t.Name.Local] = strings.TrimSpace(val)
		case xml.EndElement:
			if t.Name == start.Name {
				return nil
			}
		}
	}
}

type pomDepMgmt struct {
	Deps []pomDep `xml:"dependencies>dependency"`
}

type pomDep struct {
	GroupID    string         `xml:"groupId"`
	ArtifactID string         `xml:"artifactId"`
	Version    string         `xml:"version"`
	Scope      string         `xml:"scope"`
	Type       string         `xml:"type"`
	Classifier string         `xml:"classifier"`
	Optional   string         `xml:"optional"`
	Exclusions []pomExclusion `xml:"exclusions>exclusion"`
}

type pomExclusion struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
}

type resolvedPOM struct {
	Coord     mavenCoord
	Packaging string
	Props     map[string]string
	Managed   map[string]string // ga -> version
	Deps      []pomDep
}

type mavenResolver struct {
	repoURL  string
	cacheDir string
	client   *http.Client

	mu       sync.Mutex
	pomCache map[string]*resolvedPOM
}

func newMavenResolver(cacheDir string) *mavenResolver {
	return &mavenResolver{
		repoURL:  mavenRepoURL(),
		cacheDir: cacheDir,
		client:   &http.Client{Timeout: 30 * time.Second},
		pomCache: make(map[string]*resolvedPOM),
	}
}

func (r *mavenResolver) resolveAll(roots []mavenCoord) ([]LockedJar, error) {
	if len(roots) == 0 {
		return nil, nil
	}

	type queueItem struct {
		coord      mavenCoord
		exclusions map[string]bool
	}

	selected := make(map[string]mavenCoord)
	visitedExcl := make(map[string]map[string]bool)
	pomOnly := make(map[string]bool)
	var queue []queueItem

	for _, c := range roots {
		if prev, ok := selected[c.GA()]; !ok || compareVersions(c.Version, prev.Version) > 0 {
			selected[c.GA()] = c
		}
		queue = append(queue, queueItem{coord: c, exclusions: map[string]bool{}})
	}

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]

		cur := selected[item.coord.GA()]
		key := cur.String()
		if prevExcl, seen := visitedExcl[key]; seen {
			// Skip if every previously-excluded pattern is still excluded on this path.
			if isExclusionSuperset(item.exclusions, prevExcl) {
				continue
			}
			// Narrow tracked exclusions to the intersection so we only re-expand when new paths open up.
			narrowed := make(map[string]bool, len(prevExcl))
			for k := range prevExcl {
				if item.exclusions[k] {
					narrowed[k] = true
				}
			}
			visitedExcl[key] = narrowed
		} else {
			copied := make(map[string]bool, len(item.exclusions))
			for k := range item.exclusions {
				copied[k] = true
			}
			visitedExcl[key] = copied
		}

		pom, err := r.loadPOM(cur)
		if err != nil {
			return nil, err
		}
		if pom.Packaging == "pom" {
			pomOnly[key] = true
		}

		for _, d := range pom.Deps {
			if strings.EqualFold(strings.TrimSpace(d.Optional), "true") {
				continue
			}
			scope := strings.ToLower(strings.TrimSpace(d.Scope))
			if scope != "" && scope != "compile" && scope != "runtime" {
				continue
			}
			dtype := strings.ToLower(strings.TrimSpace(d.Type))
			if dtype != "" && dtype != "jar" && dtype != "bundle" && dtype != "pom" {
				continue
			}
			if cls := strings.TrimSpace(d.Classifier); cls != "" {
				continue
			}

			g := strings.TrimSpace(d.GroupID)
			a := strings.TrimSpace(d.ArtifactID)
			v := cleanMavenVersion(strings.TrimSpace(d.Version))
			if g == "" || a == "" {
				continue
			}
			ga := g + ":" + a
			if isExcluded(item.exclusions, g, a) {
				continue
			}
			if v == "" {
				v = cleanMavenVersion(pom.Managed[ga])
			}
			if v == "" {
				continue
			}

			childCoord := mavenCoord{Group: g, Artifact: a, Version: v}
			if prev, ok := selected[ga]; !ok || compareVersions(childCoord.Version, prev.Version) > 0 {
				selected[ga] = childCoord
			}

			nextExcl := make(map[string]bool, len(item.exclusions)+len(d.Exclusions))
			for k, ex := range item.exclusions {
				nextExcl[k] = ex
			}
			for _, ex := range d.Exclusions {
				eg := strings.TrimSpace(ex.GroupID)
				ea := strings.TrimSpace(ex.ArtifactID)
				if eg != "" && ea != "" {
					nextExcl[eg+":"+ea] = true
				}
			}
			queue = append(queue, queueItem{coord: selected[ga], exclusions: nextExcl})
		}
	}

	coords := make([]mavenCoord, 0, len(selected))
	for _, c := range selected {
		if pomOnly[c.String()] {
			continue
		}
		coords = append(coords, c)
	}
	sort.Slice(coords, func(i, j int) bool { return coords[i].String() < coords[j].String() })

	return r.downloadAndAuditParallel(coords)
}

func (r *mavenResolver) loadPOM(coord mavenCoord) (*resolvedPOM, error) {
	r.mu.Lock()
	if cached, ok := r.pomCache[coord.String()]; ok {
		r.mu.Unlock()
		return cached, nil
	}
	r.mu.Unlock()

	raw, err := r.fetchPOMBytes(coord)
	if err != nil {
		return nil, err
	}

	rawPOM, err := decodePOMXML(raw)
	if err != nil {
		return nil, fmt.Errorf("parse pom %s: %w", coord, err)
	}

	props := make(map[string]string)
	managed := make(map[string]string)

	if rawPOM.Parent != nil && rawPOM.Parent.GroupID != "" && rawPOM.Parent.ArtifactID != "" && rawPOM.Parent.Version != "" {
		parentCoord := mavenCoord{
			Group:    strings.TrimSpace(rawPOM.Parent.GroupID),
			Artifact: strings.TrimSpace(rawPOM.Parent.ArtifactID),
			Version:  strings.TrimSpace(rawPOM.Parent.Version),
		}
		parent, err := r.loadPOM(parentCoord)
		if err != nil {
			return nil, fmt.Errorf("load parent pom %s for %s: %w", parentCoord, coord, err)
		}
		for k, v := range parent.Props {
			props[k] = v
		}
		for k, v := range parent.Managed {
			managed[k] = v
		}
		props["project.parent.groupId"] = parentCoord.Group
		props["project.parent.artifactId"] = parentCoord.Artifact
		props["project.parent.version"] = parentCoord.Version
		props["parent.groupId"] = parentCoord.Group
		props["parent.version"] = parentCoord.Version
	}

	for k, v := range rawPOM.Properties.Values {
		props[k] = v
	}

	group := strings.TrimSpace(rawPOM.GroupID)
	if group == "" {
		group = coord.Group
	}
	artifact := strings.TrimSpace(rawPOM.ArtifactID)
	if artifact == "" {
		artifact = coord.Artifact
	}
	version := strings.TrimSpace(rawPOM.Version)
	if version == "" {
		version = coord.Version
	}

	props["project.groupId"] = group
	props["project.artifactId"] = artifact
	props["project.version"] = version
	props["pom.groupId"] = group
	props["pom.artifactId"] = artifact
	props["pom.version"] = version
	props["version"] = version

	var bomCoords []mavenCoord
	for _, md := range rawPOM.DepMgmt.Deps {
		mg := interpolateProps(strings.TrimSpace(md.GroupID), props)
		ma := interpolateProps(strings.TrimSpace(md.ArtifactID), props)
		mv := interpolateProps(strings.TrimSpace(md.Version), props)
		if mg == "" || ma == "" || mv == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(md.Scope), "import") && strings.EqualFold(strings.TrimSpace(md.Type), "pom") {
			bomCoords = append(bomCoords, mavenCoord{Group: mg, Artifact: ma, Version: cleanMavenVersion(mv)})
			continue
		}
		managed[mg+":"+ma] = mv
	}

	if len(bomCoords) > 0 {
		boms := make([]*resolvedPOM, len(bomCoords))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 8)
		for i, bc := range bomCoords {
			wg.Add(1)
			go func(idx int, c mavenCoord) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if bom, err := r.loadPOM(c); err == nil {
					boms[idx] = bom
				}
			}(i, bc)
		}
		wg.Wait()
		for _, bom := range boms {
			if bom == nil {
				continue
			}
			for k, bv := range bom.Managed {
				if _, exists := managed[k]; !exists {
					managed[k] = bv
				}
			}
		}
	}

	packaging := strings.ToLower(strings.TrimSpace(rawPOM.Packaging))
	if packaging == "" {
		packaging = "jar"
	}

	deps := make([]pomDep, 0, len(rawPOM.Deps))
	for _, d := range rawPOM.Deps {
		d.GroupID = interpolateProps(strings.TrimSpace(d.GroupID), props)
		d.ArtifactID = interpolateProps(strings.TrimSpace(d.ArtifactID), props)
		d.Version = interpolateProps(strings.TrimSpace(d.Version), props)
		d.Scope = interpolateProps(strings.TrimSpace(d.Scope), props)
		d.Optional = interpolateProps(strings.TrimSpace(d.Optional), props)
		d.Type = interpolateProps(strings.TrimSpace(d.Type), props)
		d.Classifier = interpolateProps(strings.TrimSpace(d.Classifier), props)
		deps = append(deps, d)
	}

	res := &resolvedPOM{
		Coord:     coord,
		Packaging: packaging,
		Props:     props,
		Managed:   managed,
		Deps:      deps,
	}

	r.mu.Lock()
	r.pomCache[coord.String()] = res
	r.mu.Unlock()
	return res, nil
}

func (r *mavenResolver) fetchPOMBytes(coord mavenCoord) ([]byte, error) {
	cachePath := filepath.Join(r.cacheDir, "deps", "poms", filepath.FromSlash(coord.relPath("pom")))
	if raw, err := os.ReadFile(cachePath); err == nil {
		return raw, nil
	}

	url := r.repoURL + "/" + coord.relPath("pom")
	raw, err := r.httpGetBytes(url)
	if err != nil {
		return nil, fmt.Errorf("fetch pom %s: %w", coord, err)
	}
	_ = writeFileAtomic(cachePath, raw)
	return raw, nil
}

var mavenRetryBaseDelay = 250 * time.Millisecond

func (r *mavenResolver) httpGetBytes(url string) ([]byte, error) {
	return mavenHTTPGet(r.client, url)
}

func mavenHTTPGet(client *http.Client, url string) ([]byte, error) {
	const maxAttempts = 4
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "ja/"+jaVersion)

		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if attempt < maxAttempts-1 {
				time.Sleep(mavenRetryBaseDelay << attempt)
				continue
			}
			return nil, err
		}

		if resp.StatusCode == http.StatusOK {
			raw, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return raw, readErr
		}

		retryAfter := resp.Header.Get("Retry-After")
		statusCode := resp.StatusCode
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		lastErr = fmt.Errorf("GET %s returned HTTP %d", url, statusCode)
		if !isRetryableHTTPStatus(statusCode) || attempt == maxAttempts-1 {
			if retryAfter != "" {
				return nil, fmt.Errorf("GET %s returned HTTP %d (Retry-After: %s)", url, statusCode, retryAfter)
			}
			return nil, lastErr
		}

		delay, ok := parseRetryDelay(retryAfter, attempt)
		if !ok {
			return nil, fmt.Errorf("GET %s returned HTTP %d (Retry-After: %s)", url, statusCode, retryAfter)
		}
		time.Sleep(delay)
	}
	return nil, lastErr
}

func isRetryableHTTPStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout
}

func parseRetryDelay(retryAfter string, attempt int) (time.Duration, bool) {
	retryAfter = strings.TrimSpace(retryAfter)
	if retryAfter == "" {
		return mavenRetryBaseDelay << attempt, true
	}
	if secs, err := strconv.Atoi(retryAfter); err == nil {
		if secs > 30 {
			return 0, false
		}
		if secs <= 0 {
			return mavenRetryBaseDelay, true
		}
		return time.Duration(secs) * time.Second, true
	}
	if when, err := http.ParseTime(retryAfter); err == nil {
		d := time.Until(when)
		if d > 30*time.Second {
			return 0, false
		}
		if d <= 0 {
			return mavenRetryBaseDelay, true
		}
		return d, true
	}
	return mavenRetryBaseDelay << attempt, true
}

func mavenCoordMetaPath(cacheDir string, coord mavenCoord) string {
	return filepath.Join(cacheDir, "deps", "poms", filepath.FromSlash(coord.relPath("jar.meta")))
}

func readCachedCoordSHA(cacheDir string, coord mavenCoord, expectedURL string) (string, string, bool) {
	raw, err := os.ReadFile(mavenCoordMetaPath(cacheDir, coord))
	if err != nil {
		return "", "", false
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) != expectedURL {
		return "", "", false
	}
	shaHex := strings.TrimSpace(lines[1])
	if shaHex == "" {
		return "", "", false
	}
	jarPath := mavenCachedJarPath(cacheDir, shaHex)
	if _, err := os.Stat(jarPath); err != nil {
		return "", "", false
	}
	return shaHex, jarPath, true
}

func writeCachedCoordSHA(cacheDir string, coord mavenCoord, jarURL, shaHex string) {
	_ = writeFileAtomic(mavenCoordMetaPath(cacheDir, coord), []byte(jarURL+"\n"+shaHex+"\n"))
}

func (r *mavenResolver) downloadAndAuditParallel(coords []mavenCoord) ([]LockedJar, error) {
	results := make([]LockedJar, len(coords))
	errs := make([]error, len(coords))

	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup

	for i, c := range coords {
		wg.Add(1)
		go func(idx int, coord mavenCoord) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			jarURL := r.repoURL + "/" + coord.relPath("jar")
			shaHex, jarPath, cached := readCachedCoordSHA(r.cacheDir, coord, jarURL)
			if !cached {
				raw, err := r.httpGetBytes(jarURL)
				if err != nil {
					errs[idx] = fmt.Errorf("download jar %s: %w", coord, err)
					return
				}
				sum := sha256.Sum256(raw)
				shaHex = hex.EncodeToString(sum[:])

				jarPath = mavenCachedJarPath(r.cacheDir, shaHex)
				if _, err := os.Stat(jarPath); os.IsNotExist(err) {
					if err := writeFileAtomic(jarPath, raw); err != nil {
						errs[idx] = fmt.Errorf("cache jar %s: %w", coord, err)
						return
					}
				}
				writeCachedCoordSHA(r.cacheDir, coord, jarURL, shaHex)
			}

			usesRefl, err := jarUsesReflection(jarPath)
			if err != nil {
				errs[idx] = fmt.Errorf("audit jar %s: %w", coord, err)
				return
			}

			results[idx] = LockedJar{
				Coord:          coord.String(),
				URL:            jarURL,
				SHA256:         shaHex,
				UsesReflection: usesRefl,
			}
		}(i, c)
	}

	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

func ensureLockedMavenJars(cacheDir string, locked []LockedJar) ([]string, error) {
	if len(locked) == 0 {
		return nil, nil
	}

	paths := make([]string, len(locked))
	var missing []int
	for i, entry := range locked {
		p := mavenCachedJarPath(cacheDir, entry.SHA256)
		paths[i] = p
		if _, err := os.Stat(p); err != nil {
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return paths, nil
	}

	client := &http.Client{Timeout: 30 * time.Second}
	errs := make([]error, len(missing))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup

	for k, idx := range missing {
		wg.Add(1)
		go func(errIdx int, entry LockedJar, dst string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			raw, err := mavenHTTPGet(client, entry.URL)
			if err != nil {
				errs[errIdx] = fmt.Errorf("fetch locked jar %s: %w", entry.Coord, err)
				return
			}
			sum := sha256.Sum256(raw)
			got := hex.EncodeToString(sum[:])
			if got != entry.SHA256 {
				errs[errIdx] = fmt.Errorf("sha256 mismatch for %s: expected %s, got %s", entry.Coord, entry.SHA256, got)
				return
			}
			if err := writeFileAtomic(dst, raw); err != nil {
				errs[errIdx] = fmt.Errorf("cache locked jar %s: %w", entry.Coord, err)
				return
			}
		}(k, locked[idx], paths[idx])
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func mavenCachedJarPath(cacheDir, shaHex string) string {
	return filepath.Join(cacheDir, "deps", "maven", shaHex+".jar")
}

func decodePOMXML(raw []byte) (pomProject, error) {
	var p pomProject
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(strings.TrimSpace(charset)) {
		case "iso-8859-1", "latin1", "latin-1", "windows-1252", "us-ascii":
			return &latin1Reader{r: input}, nil
		default:
			return input, nil
		}
	}
	if err := dec.Decode(&p); err != nil {
		return pomProject{}, err
	}
	return p, nil
}

type latin1Reader struct {
	r   io.Reader
	buf []byte
}

func (l *latin1Reader) Read(p []byte) (int, error) {
	if len(l.buf) > 0 {
		n := copy(p, l.buf)
		l.buf = l.buf[n:]
		return n, nil
	}
	tmp := make([]byte, 512)
	n, err := l.r.Read(tmp)
	if n > 0 {
		var out bytes.Buffer
		for _, b := range tmp[:n] {
			out.WriteRune(rune(b))
		}
		encoded := out.Bytes()
		copied := copy(p, encoded)
		if copied < len(encoded) {
			l.buf = append(l.buf[:0], encoded[copied:]...)
		}
		return copied, err
	}
	return 0, err
}

func interpolateProps(s string, props map[string]string) string {
	for pass := 0; pass < 8 && strings.Contains(s, "${"); pass++ {
		changed := false
		var b strings.Builder
		for i := 0; i < len(s); {
			start := strings.Index(s[i:], "${")
			if start < 0 {
				b.WriteString(s[i:])
				break
			}
			b.WriteString(s[i : i+start])
			rest := s[i+start+2:]
			end := strings.IndexByte(rest, '}')
			if end < 0 {
				b.WriteString(s[i+start:])
				break
			}
			key := rest[:end]
			if val, ok := props[key]; ok {
				b.WriteString(val)
				changed = true
			} else {
				b.WriteString("${")
				b.WriteString(key)
				b.WriteByte('}')
			}
			i += start + 2 + end + 1
		}
		s = b.String()
		if !changed {
			break
		}
	}
	return s
}

func isExcluded(exclusions map[string]bool, group, artifact string) bool {
	return exclusions[group+":"+artifact] || exclusions[group+":*"] || exclusions["*:"+artifact] || exclusions["*:*"]
}

func isExclusionSuperset(candidate, prev map[string]bool) bool {
	for k := range prev {
		if !candidate[k] {
			return false
		}
	}
	return true
}

func cleanMavenVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	if strings.HasPrefix(v, "[") || strings.HasPrefix(v, "(") {
		v = strings.Trim(v, "[]()")
		parts := strings.Split(v, ",")
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				return p
			}
		}
	}
	return v
}

func compareVersions(a, b string) int {
	a = strings.TrimPrefix(strings.TrimSpace(a), "v")
	b = strings.TrimPrefix(strings.TrimSpace(b), "v")
	if a == b {
		return 0
	}
	ap := splitVersionTokens(a)
	bp := splitVersionTokens(b)
	n := len(ap)
	if len(bp) > n {
		n = len(bp)
	}
	for i := 0; i < n; i++ {
		var at, bt string
		if i < len(ap) {
			at = ap[i]
		}
		if i < len(bp) {
			bt = bp[i]
		}
		an, aNum := parseVersionInt(at)
		bn, bNum := parseVersionInt(bt)
		switch {
		case aNum && bNum:
			if an != bn {
				if an < bn {
					return -1
				}
				return 1
			}
		case aNum && bt == "":
			if an != 0 {
				return 1
			}
		case bNum && at == "":
			if bn != 0 {
				return -1
			}
		case aNum:
			return 1
		case bNum:
			return -1
		default:
			ar, aKnown := qualifierRank(at)
			br, bKnown := qualifierRank(bt)
			if aKnown && bKnown {
				if ar != br {
					if ar < br {
						return -1
					}
					return 1
				}
				continue
			}
			al := strings.ToLower(at)
			bl := strings.ToLower(bt)
			if al != bl {
				if al < bl {
					return -1
				}
				return 1
			}
		}
	}
	return 0
}

func parseVersionInt(tok string) (int, bool) {
	if tok == "" {
		return 0, false
	}
	n, err := strconv.Atoi(tok)
	return n, err == nil
}

func qualifierRank(tok string) (int, bool) {
	switch strings.ToLower(tok) {
	case "alpha", "a":
		return -5, true
	case "beta", "b":
		return -4, true
	case "milestone", "m":
		return -3, true
	case "rc", "cr":
		return -2, true
	case "snapshot", "preview", "dev":
		return -1, true
	case "", "ga", "final", "release":
		return 0, true
	case "sp":
		return 1, true
	default:
		return 0, false
	}
}

func splitVersionTokens(v string) []string {
	var out []string
	var cur strings.Builder
	kind := 0 // 1 = digit, 2 = letter/other
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
		kind = 0
	}
	for _, r := range v {
		if r == '.' || r == '-' || r == '_' || r == '+' {
			flush()
			continue
		}
		next := 2
		if r >= '0' && r <= '9' {
			next = 1
		}
		if kind != 0 && kind != next {
			flush()
		}
		kind = next
		cur.WriteRune(r)
	}
	flush()
	return out
}
