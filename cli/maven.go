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

func (coord mavenCoord) GA() string { return coord.Group + ":" + coord.Artifact }
func (coord mavenCoord) String() string {
	return coord.Group + ":" + coord.Artifact + ":" + coord.Version
}

func (coord mavenCoord) relPath(extension string) string {
	groupPath := strings.ReplaceAll(coord.Group, ".", "/")
	return fmt.Sprintf("%s/%s/%s/%s-%s.%s", groupPath, coord.Artifact, coord.Version, coord.Artifact, coord.Version, extension)
}

func parseMavenCoord(spec string) (mavenCoord, error) {
	spec = strings.TrimPrefix(strings.TrimSpace(spec), "maven:")
	parts := strings.Split(spec, ":")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return mavenCoord{}, fmt.Errorf("invalid maven coordinate %q (expected group:artifact:version)", spec)
	}
	return mavenCoord{Group: parts[0], Artifact: parts[1], Version: parts[2]}, nil
}

func mavenRepoURL() string {
	if repoURL := strings.TrimSpace(os.Getenv("JA_MAVEN_REPO")); repoURL != "" {
		return strings.TrimRight(repoURL, "/")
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

func (props *pomProps) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	props.Values = make(map[string]string)
	for {
		token, err := decoder.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch elem := token.(type) {
		case xml.StartElement:
			var value string
			if err := decoder.DecodeElement(&value, &elem); err != nil {
				return err
			}
			props.Values[elem.Name.Local] = strings.TrimSpace(value)
		case xml.EndElement:
			if elem.Name == start.Name {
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

func (resolver *mavenResolver) resolveAll(roots []mavenCoord) ([]LockedJar, error) {
	if len(roots) == 0 {
		return nil, nil
	}

	type queueItem struct {
		coord      mavenCoord
		exclusions map[string]bool
	}

	selected := make(map[string]mavenCoord)
	visitedExclusions := make(map[string]map[string]bool)
	pomOnly := make(map[string]bool)
	var queue []queueItem

	for _, root := range roots {
		if existing, ok := selected[root.GA()]; !ok || compareVersions(root.Version, existing.Version) > 0 {
			selected[root.GA()] = root
		}
		queue = append(queue, queueItem{coord: root, exclusions: map[string]bool{}})
	}

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]

		current := selected[item.coord.GA()]
		coordKey := current.String()
		if prevExclusions, seen := visitedExclusions[coordKey]; seen {
			// Skip if every previously-excluded pattern is still excluded on this path.
			if isExclusionSuperset(item.exclusions, prevExclusions) {
				continue
			}
			// Narrow tracked exclusions to the intersection so we only re-expand when new paths open up.
			narrowed := make(map[string]bool, len(prevExclusions))
			for pattern := range prevExclusions {
				if item.exclusions[pattern] {
					narrowed[pattern] = true
				}
			}
			visitedExclusions[coordKey] = narrowed
		} else {
			copied := make(map[string]bool, len(item.exclusions))
			for pattern := range item.exclusions {
				copied[pattern] = true
			}
			visitedExclusions[coordKey] = copied
		}

		pom, err := resolver.loadPOM(current)
		if err != nil {
			return nil, err
		}
		if pom.Packaging == "pom" {
			pomOnly[coordKey] = true
		}

		for _, dep := range pom.Deps {
			if strings.EqualFold(strings.TrimSpace(dep.Optional), "true") {
				continue
			}
			scope := strings.ToLower(strings.TrimSpace(dep.Scope))
			if scope != "" && scope != "compile" && scope != "runtime" {
				continue
			}
			depType := strings.ToLower(strings.TrimSpace(dep.Type))
			if depType != "" && depType != "jar" && depType != "bundle" && depType != "pom" {
				continue
			}
			if classifier := strings.TrimSpace(dep.Classifier); classifier != "" {
				continue
			}

			groupID := strings.TrimSpace(dep.GroupID)
			artifactID := strings.TrimSpace(dep.ArtifactID)
			version := cleanMavenVersion(strings.TrimSpace(dep.Version))
			if groupID == "" || artifactID == "" {
				continue
			}
			groupArtifact := groupID + ":" + artifactID
			if isExcluded(item.exclusions, groupID, artifactID) {
				continue
			}
			if version == "" {
				version = cleanMavenVersion(pom.Managed[groupArtifact])
			}
			if version == "" {
				continue
			}

			childCoord := mavenCoord{Group: groupID, Artifact: artifactID, Version: version}
			if existing, ok := selected[groupArtifact]; !ok || compareVersions(childCoord.Version, existing.Version) > 0 {
				selected[groupArtifact] = childCoord
			}

			nextExclusions := make(map[string]bool, len(item.exclusions)+len(dep.Exclusions))
			for pattern, excluded := range item.exclusions {
				nextExclusions[pattern] = excluded
			}
			for _, exclusion := range dep.Exclusions {
				exclGroupID := strings.TrimSpace(exclusion.GroupID)
				exclArtifactID := strings.TrimSpace(exclusion.ArtifactID)
				if exclGroupID != "" && exclArtifactID != "" {
					nextExclusions[exclGroupID+":"+exclArtifactID] = true
				}
			}
			queue = append(queue, queueItem{coord: selected[groupArtifact], exclusions: nextExclusions})
		}
	}

	coords := make([]mavenCoord, 0, len(selected))
	for _, coord := range selected {
		if pomOnly[coord.String()] {
			continue
		}
		coords = append(coords, coord)
	}
	sort.Slice(coords, func(i, j int) bool { return coords[i].String() < coords[j].String() })

	return resolver.downloadAndAuditParallel(coords)
}

func (resolver *mavenResolver) loadPOM(coord mavenCoord) (*resolvedPOM, error) {
	resolver.mu.Lock()
	if cached, ok := resolver.pomCache[coord.String()]; ok {
		resolver.mu.Unlock()
		return cached, nil
	}
	resolver.mu.Unlock()

	pomBytes, err := resolver.fetchPOMBytes(coord)
	if err != nil {
		return nil, err
	}

	rawPOM, err := decodePOMXML(pomBytes)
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
		parent, err := resolver.loadPOM(parentCoord)
		if err != nil {
			return nil, fmt.Errorf("load parent pom %s for %s: %w", parentCoord, coord, err)
		}
		for key, value := range parent.Props {
			props[key] = value
		}
		for key, value := range parent.Managed {
			managed[key] = value
		}
		props["project.parent.groupId"] = parentCoord.Group
		props["project.parent.artifactId"] = parentCoord.Artifact
		props["project.parent.version"] = parentCoord.Version
		props["parent.groupId"] = parentCoord.Group
		props["parent.version"] = parentCoord.Version
	}

	for key, value := range rawPOM.Properties.Values {
		props[key] = value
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
	for _, managedDep := range rawPOM.DepMgmt.Deps {
		managedGroupID := interpolateProps(strings.TrimSpace(managedDep.GroupID), props)
		managedArtifactID := interpolateProps(strings.TrimSpace(managedDep.ArtifactID), props)
		managedVersion := interpolateProps(strings.TrimSpace(managedDep.Version), props)
		if managedGroupID == "" || managedArtifactID == "" || managedVersion == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(managedDep.Scope), "import") && strings.EqualFold(strings.TrimSpace(managedDep.Type), "pom") {
			bomCoords = append(bomCoords, mavenCoord{Group: managedGroupID, Artifact: managedArtifactID, Version: cleanMavenVersion(managedVersion)})
			continue
		}
		managed[managedGroupID+":"+managedArtifactID] = managedVersion
	}

	if len(bomCoords) > 0 {
		boms := make([]*resolvedPOM, len(bomCoords))
		var waitGroup sync.WaitGroup
		semaphore := make(chan struct{}, 8)
		for i, bomCoord := range bomCoords {
			waitGroup.Add(1)
			go func(index int, targetCoord mavenCoord) {
				defer waitGroup.Done()
				semaphore <- struct{}{}
				defer func() { <-semaphore }()
				if bom, err := resolver.loadPOM(targetCoord); err == nil {
					boms[index] = bom
				}
			}(i, bomCoord)
		}
		waitGroup.Wait()
		for _, bom := range boms {
			if bom == nil {
				continue
			}
			for groupArtifact, bomVersion := range bom.Managed {
				if _, exists := managed[groupArtifact]; !exists {
					managed[groupArtifact] = bomVersion
				}
			}
		}
	}

	packaging := strings.ToLower(strings.TrimSpace(rawPOM.Packaging))
	if packaging == "" {
		packaging = "jar"
	}

	deps := make([]pomDep, 0, len(rawPOM.Deps))
	for _, dep := range rawPOM.Deps {
		dep.GroupID = interpolateProps(strings.TrimSpace(dep.GroupID), props)
		dep.ArtifactID = interpolateProps(strings.TrimSpace(dep.ArtifactID), props)
		dep.Version = interpolateProps(strings.TrimSpace(dep.Version), props)
		dep.Scope = interpolateProps(strings.TrimSpace(dep.Scope), props)
		dep.Optional = interpolateProps(strings.TrimSpace(dep.Optional), props)
		dep.Type = interpolateProps(strings.TrimSpace(dep.Type), props)
		dep.Classifier = interpolateProps(strings.TrimSpace(dep.Classifier), props)
		deps = append(deps, dep)
	}

	resolved := &resolvedPOM{
		Coord:     coord,
		Packaging: packaging,
		Props:     props,
		Managed:   managed,
		Deps:      deps,
	}

	resolver.mu.Lock()
	resolver.pomCache[coord.String()] = resolved
	resolver.mu.Unlock()
	return resolved, nil
}

func (resolver *mavenResolver) fetchPOMBytes(coord mavenCoord) ([]byte, error) {
	cachePath := filepath.Join(resolver.cacheDir, "deps", "poms", filepath.FromSlash(coord.relPath("pom")))
	if pomBytes, err := os.ReadFile(cachePath); err == nil {
		return pomBytes, nil
	}

	url := resolver.repoURL + "/" + coord.relPath("pom")
	pomBytes, err := resolver.httpGetBytes(url)
	if err != nil {
		return nil, fmt.Errorf("fetch pom %s: %w", coord, err)
	}
	_ = writeFileAtomic(cachePath, pomBytes)
	return pomBytes, nil
}

var mavenRetryBaseDelay = 250 * time.Millisecond

func (resolver *mavenResolver) httpGetBytes(url string) ([]byte, error) {
	return mavenHTTPGet(resolver.client, url)
}

func mavenHTTPGet(client *http.Client, url string) ([]byte, error) {
	const maxAttempts = 4
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		request, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("User-Agent", "ja/"+jaVersion)

		response, err := client.Do(request)
		if err != nil {
			lastErr = err
			if attempt < maxAttempts-1 {
				time.Sleep(mavenRetryBaseDelay << attempt)
				continue
			}
			return nil, err
		}

		if response.StatusCode == http.StatusOK {
			body, readErr := io.ReadAll(response.Body)
			_ = response.Body.Close()
			return body, readErr
		}

		retryAfter := response.Header.Get("Retry-After")
		statusCode := response.StatusCode
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()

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

func isRetryableHTTPStatus(statusCode int) bool {
	return statusCode == http.StatusTooManyRequests ||
		statusCode == http.StatusBadGateway ||
		statusCode == http.StatusServiceUnavailable ||
		statusCode == http.StatusGatewayTimeout
}

func parseRetryDelay(retryAfter string, attempt int) (time.Duration, bool) {
	retryAfter = strings.TrimSpace(retryAfter)
	if retryAfter == "" {
		return mavenRetryBaseDelay << attempt, true
	}
	if seconds, err := strconv.Atoi(retryAfter); err == nil {
		if seconds > 30 {
			return 0, false
		}
		if seconds <= 0 {
			return mavenRetryBaseDelay, true
		}
		return time.Duration(seconds) * time.Second, true
	}
	if retryAt, err := http.ParseTime(retryAfter); err == nil {
		delay := time.Until(retryAt)
		if delay > 30*time.Second {
			return 0, false
		}
		if delay <= 0 {
			return mavenRetryBaseDelay, true
		}
		return delay, true
	}
	return mavenRetryBaseDelay << attempt, true
}

func mavenCoordMetaPath(cacheDir string, coord mavenCoord) string {
	return filepath.Join(cacheDir, "deps", "poms", filepath.FromSlash(coord.relPath("jar.meta")))
}

func readCachedCoordSHA(cacheDir string, coord mavenCoord, expectedURL string) (string, string, bool) {
	metaBytes, err := os.ReadFile(mavenCoordMetaPath(cacheDir, coord))
	if err != nil {
		return "", "", false
	}
	lines := strings.Split(strings.TrimSpace(string(metaBytes)), "\n")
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

func (resolver *mavenResolver) downloadAndAuditParallel(coords []mavenCoord) ([]LockedJar, error) {
	results := make([]LockedJar, len(coords))
	downloadErrs := make([]error, len(coords))

	semaphore := make(chan struct{}, 8)
	var waitGroup sync.WaitGroup

	for i, coord := range coords {
		waitGroup.Add(1)
		go func(index int, targetCoord mavenCoord) {
			defer waitGroup.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			jarURL := resolver.repoURL + "/" + targetCoord.relPath("jar")
			shaHex, jarPath, cached := readCachedCoordSHA(resolver.cacheDir, targetCoord, jarURL)
			if !cached {
				jarBytes, err := resolver.httpGetBytes(jarURL)
				if err != nil {
					downloadErrs[index] = fmt.Errorf("download jar %s: %w", targetCoord, err)
					return
				}
				checksum := sha256.Sum256(jarBytes)
				shaHex = hex.EncodeToString(checksum[:])

				jarPath = mavenCachedJarPath(resolver.cacheDir, shaHex)
				if _, err := os.Stat(jarPath); os.IsNotExist(err) {
					if err := writeFileAtomic(jarPath, jarBytes); err != nil {
						downloadErrs[index] = fmt.Errorf("cache jar %s: %w", targetCoord, err)
						return
					}
				}
				writeCachedCoordSHA(resolver.cacheDir, targetCoord, jarURL, shaHex)
			}

			usesReflection, err := jarUsesReflection(jarPath)
			if err != nil {
				downloadErrs[index] = fmt.Errorf("audit jar %s: %w", targetCoord, err)
				return
			}

			results[index] = LockedJar{
				Coord:          targetCoord.String(),
				URL:            jarURL,
				SHA256:         shaHex,
				UsesReflection: usesReflection,
			}
		}(i, coord)
	}

	waitGroup.Wait()
	for _, err := range downloadErrs {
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
		jarPath := mavenCachedJarPath(cacheDir, entry.SHA256)
		paths[i] = jarPath
		if _, err := os.Stat(jarPath); err != nil {
			missing = append(missing, i)
		}
	}
	if len(missing) == 0 {
		return paths, nil
	}

	client := &http.Client{Timeout: 30 * time.Second}
	fetchErrs := make([]error, len(missing))
	semaphore := make(chan struct{}, 8)
	var waitGroup sync.WaitGroup

	for errIndex, lockedIndex := range missing {
		waitGroup.Add(1)
		go func(resultIndex int, entry LockedJar, destPath string) {
			defer waitGroup.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()

			jarBytes, err := mavenHTTPGet(client, entry.URL)
			if err != nil {
				fetchErrs[resultIndex] = fmt.Errorf("fetch locked jar %s: %w", entry.Coord, err)
				return
			}
			checksum := sha256.Sum256(jarBytes)
			actualSHA := hex.EncodeToString(checksum[:])
			if actualSHA != entry.SHA256 {
				fetchErrs[resultIndex] = fmt.Errorf("sha256 mismatch for %s: expected %s, got %s", entry.Coord, entry.SHA256, actualSHA)
				return
			}
			if err := writeFileAtomic(destPath, jarBytes); err != nil {
				fetchErrs[resultIndex] = fmt.Errorf("cache locked jar %s: %w", entry.Coord, err)
				return
			}
		}(errIndex, locked[lockedIndex], paths[lockedIndex])
	}
	waitGroup.Wait()

	for _, err := range fetchErrs {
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
	var project pomProject
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	decoder.CharsetReader = func(charset string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(strings.TrimSpace(charset)) {
		case "iso-8859-1", "latin1", "latin-1", "windows-1252", "us-ascii":
			return &latin1Reader{r: input}, nil
		default:
			return input, nil
		}
	}
	if err := decoder.Decode(&project); err != nil {
		return pomProject{}, err
	}
	return project, nil
}

type latin1Reader struct {
	r   io.Reader
	buf []byte
}

func (reader *latin1Reader) Read(dest []byte) (int, error) {
	if len(reader.buf) > 0 {
		copied := copy(dest, reader.buf)
		reader.buf = reader.buf[copied:]
		return copied, nil
	}
	chunk := make([]byte, 512)
	bytesRead, err := reader.r.Read(chunk)
	if bytesRead > 0 {
		var encodedBuf bytes.Buffer
		for _, rawByte := range chunk[:bytesRead] {
			encodedBuf.WriteRune(rune(rawByte))
		}
		encoded := encodedBuf.Bytes()
		copied := copy(dest, encoded)
		if copied < len(encoded) {
			reader.buf = append(reader.buf[:0], encoded[copied:]...)
		}
		return copied, err
	}
	return 0, err
}

func interpolateProps(input string, props map[string]string) string {
	for pass := 0; pass < 8 && strings.Contains(input, "${"); pass++ {
		changed := false
		var builder strings.Builder
		for pos := 0; pos < len(input); {
			start := strings.Index(input[pos:], "${")
			if start < 0 {
				builder.WriteString(input[pos:])
				break
			}
			builder.WriteString(input[pos : pos+start])
			rest := input[pos+start+2:]
			end := strings.IndexByte(rest, '}')
			if end < 0 {
				builder.WriteString(input[pos+start:])
				break
			}
			key := rest[:end]
			if value, ok := props[key]; ok {
				builder.WriteString(value)
				changed = true
			} else {
				builder.WriteString("${")
				builder.WriteString(key)
				builder.WriteByte('}')
			}
			pos += start + 2 + end + 1
		}
		input = builder.String()
		if !changed {
			break
		}
	}
	return input
}

func isExcluded(exclusions map[string]bool, group, artifact string) bool {
	return exclusions[group+":"+artifact] || exclusions[group+":*"] || exclusions["*:"+artifact] || exclusions["*:*"]
}

func isExclusionSuperset(candidate, prev map[string]bool) bool {
	for pattern := range prev {
		if !candidate[pattern] {
			return false
		}
	}
	return true
}

func cleanMavenVersion(version string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		return ""
	}
	if strings.HasPrefix(version, "[") || strings.HasPrefix(version, "(") {
		version = strings.Trim(version, "[]()")
		parts := strings.Split(version, ",")
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part != "" {
				return part
			}
		}
	}
	return version
}

func compareVersions(versionA, versionB string) int {
	versionA = strings.TrimPrefix(strings.TrimSpace(versionA), "v")
	versionB = strings.TrimPrefix(strings.TrimSpace(versionB), "v")
	if versionA == versionB {
		return 0
	}
	tokensA := splitVersionTokens(versionA)
	tokensB := splitVersionTokens(versionB)
	maxLen := len(tokensA)
	if len(tokensB) > maxLen {
		maxLen = len(tokensB)
	}
	for i := 0; i < maxLen; i++ {
		var tokenA, tokenB string
		if i < len(tokensA) {
			tokenA = tokensA[i]
		}
		if i < len(tokensB) {
			tokenB = tokensB[i]
		}
		numA, isNumA := parseVersionInt(tokenA)
		numB, isNumB := parseVersionInt(tokenB)
		switch {
		case isNumA && isNumB:
			if numA != numB {
				if numA < numB {
					return -1
				}
				return 1
			}
		case isNumA && tokenB == "":
			if numA != 0 {
				return 1
			}
		case isNumB && tokenA == "":
			if numB != 0 {
				return -1
			}
		case isNumA:
			return 1
		case isNumB:
			return -1
		default:
			rankA, knownA := qualifierRank(tokenA)
			rankB, knownB := qualifierRank(tokenB)
			if knownA && knownB {
				if rankA != rankB {
					if rankA < rankB {
						return -1
					}
					return 1
				}
				continue
			}
			lowerA := strings.ToLower(tokenA)
			lowerB := strings.ToLower(tokenB)
			if lowerA != lowerB {
				if lowerA < lowerB {
					return -1
				}
				return 1
			}
		}
	}
	return 0
}

func parseVersionInt(token string) (int, bool) {
	if token == "" {
		return 0, false
	}
	value, err := strconv.Atoi(token)
	return value, err == nil
}

func qualifierRank(token string) (int, bool) {
	switch strings.ToLower(token) {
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

func splitVersionTokens(version string) []string {
	var tokens []string
	var current strings.Builder
	tokenKind := 0 // 1 = digit, 2 = letter/other
	flush := func() {
		if current.Len() > 0 {
			tokens = append(tokens, current.String())
			current.Reset()
		}
		tokenKind = 0
	}
	for _, char := range version {
		if char == '.' || char == '-' || char == '_' || char == '+' {
			flush()
			continue
		}
		nextKind := 2
		if char >= '0' && char <= '9' {
			nextKind = 1
		}
		if tokenKind != 0 && tokenKind != nextKind {
			flush()
		}
		tokenKind = nextKind
		current.WriteRune(char)
	}
	flush()
	return tokens
}
