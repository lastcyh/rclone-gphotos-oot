package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	rcloneBin   = "/usr/local/bin/rclone-gphotos"
	rcloneConf  = "/opt/rclone-gphotos/rclone.conf"
	rcloneCache = "/opt/rclone-gphotos/cache"
	dbPath      = "/opt/rclone-gphotos/cache/gphotosmobile/gphotos.db"
	backupPath  = "/opt/rclone-gphotos/backups/gphotos.db.bak"
	envPath     = "/opt/rclone-gphotos/organizer.env"
	inboxDir    = "TG下载"
	unsortedDir = "TG下载/待整理"
)

var videoExts = map[string]bool{
	".mp4": true, ".mkv": true, ".mov": true, ".webm": true,
	".ts": true, ".avi": true, ".m4v": true,
}

var groupPrefixRe = regexp.MustCompile(`(?i)^(?:studio[\s_.\-]*greentea|ani|lolihouse|sakurato|nc[\s_.\-]*raws|sweetsub|nekomoe[\s_.\-]*kissaten|vcb[\s_.\-]*studio|beansub|lililicious|crunchyroll|subsplease|erai[\s_.\-]*raws|dmhy|kisssub|澄空学园|漫猫字幕组|诸神字幕组|幻樱字幕组|喵萌奶茶屋|桜都字幕组)[\s_.\-]+`)
var leadingBracketRe = regexp.MustCompile(`^(?:\[[^\]]+\]|【[^】]+】|\([^\)]+\))[\s_.\-]*`)
var yearRe = regexp.MustCompile(`(?:^|[\s_.\-\(])((?:19|20)\d{2})(?:$|[\s_.\-\)])`)
var patSE = regexp.MustCompile(`(?i)s(\d{1,2})[\s_.\-]*ep?(\d{1,3})`)
var patZhEp = regexp.MustCompile(`第(\d{1,3})[话話集]`)
var patEp = regexp.MustCompile(`(?i)(?:^|[\s_.\-])ep?(\d{1,3})(?:$|[\s_.\-])`)
var patTailNum = regexp.MustCompile(`(?i)[\s_.\-](\d{2,3})(?:v\d)?(?:$|[\s_.\-]|webrip|web|baha|1080|720|2160|4k|hevc|avc|bdrip|x26)`)
var techStopRe = regexp.MustCompile(`(?i)(?:1080[pi]|2160[pi]|720[pi]|4k|hevc|avc|h\.?26[45]|x26[45]|10bit|8bit|webrip|web[\-_.]?dl|bdrip|bluray|hdtv|baha|aac|flac|ac3|dts|cht|chs|jpsc|jptc|big5|mp4|mkv|raw|uncensored)`)
var seasonTailRe = regexp.MustCompile(`(?i)(?:season[\s_.\-]*|s|第)(\d{1,2})(?:季|期)?\s*$`)
var invalidCharRe = regexp.MustCompile(`[\\/:*?"<>|]`)
var multiSpaceRe = regexp.MustCompile(`\s+`)
var sepRe = regexp.MustCompile(`[_\.]+`)
var trailingDashRe = regexp.MustCompile(`\s*-\s*$`)

type parsedInfo struct {
	Title   string
	Year    string
	Season  int
	Episode int
	HasEp   bool
	Ext     string
}

type mediaHit struct {
	Name    string
	Year    string
	IsAnime bool
	Source  string
}

var httpClient = &http.Client{Timeout: 12 * time.Second}

func loadEnv() map[string]string {
	res := map[string]string{}
	f, err := os.Open(envPath)
	if err != nil {
		return res
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			res[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return res
}

func sanitizeFilename(name string) string {
	name = invalidCharRe.ReplaceAllString(name, " ")
	name = multiSpaceRe.ReplaceAllString(name, " ")
	return strings.Trim(name, " .")
}

func parseFilename(filename string) parsedInfo {
	ext := strings.ToLower(filepath.Ext(filename))
	work := strings.TrimSuffix(filename, filepath.Ext(filename))

	work = leadingBracketRe.ReplaceAllString(work, "")
	work = groupPrefixRe.ReplaceAllString(work, "")

	year := ""
	if ym := yearRe.FindStringSubmatch(work); len(ym) >= 2 {
		year = ym[1]
	}

	season := 0
	episode := 0
	hasEp := false
	titleCut := len(work)

	if loc := patSE.FindStringSubmatchIndex(work); loc != nil {
		season, _ = strconv.Atoi(work[loc[2]:loc[3]])
		episode, _ = strconv.Atoi(work[loc[4]:loc[5]])
		hasEp = true
		titleCut = loc[0]
	} else if loc := patZhEp.FindStringSubmatchIndex(work); loc != nil {
		episode, _ = strconv.Atoi(work[loc[2]:loc[3]])
		hasEp = true
		titleCut = loc[0]
	} else if loc := patEp.FindStringSubmatchIndex(work); loc != nil {
		episode, _ = strconv.Atoi(work[loc[2]:loc[3]])
		hasEp = true
		titleCut = loc[0]
	} else if loc := patTailNum.FindStringSubmatchIndex(work); loc != nil {
		val, _ := strconv.Atoi(work[loc[2]:loc[3]])
		if val < 1900 {
			episode = val
			hasEp = true
			titleCut = loc[0]
		}
	}

	rawTitle := work[:titleCut]
	if loc := techStopRe.FindStringIndex(rawTitle); loc != nil {
		rawTitle = rawTitle[:loc[0]]
	}

	if hasEp && season == 0 {
		if loc := seasonTailRe.FindStringSubmatchIndex(rawTitle); loc != nil {
			season, _ = strconv.Atoi(rawTitle[loc[2]:loc[3]])
			rawTitle = rawTitle[:loc[0]]
		} else {
			season = 1
		}
	}

	if year != "" {
		yrTail := regexp.MustCompile(`[\s_.\-\(]*` + regexp.QuoteMeta(year) + `[\s_.\-\)]*$`)
		rawTitle = yrTail.ReplaceAllString(rawTitle, "")
	}

	clean := sepRe.ReplaceAllString(rawTitle, " ")
	clean = trailingDashRe.ReplaceAllString(clean, "")
	clean = strings.TrimSpace(multiSpaceRe.ReplaceAllString(clean, " "))

	return parsedInfo{
		Title:   clean,
		Year:    year,
		Season:  season,
		Episode: episode,
		HasEp:   hasEp,
		Ext:     ext,
	}
}

func searchTMDB(query, mediaType, apiKey, year string) *mediaHit {
	if apiKey == "" || query == "" {
		return nil
	}
	doReq := func(withYear bool) *mediaHit {
		q := url.Values{}
		q.Set("api_key", apiKey)
		q.Set("query", query)
		q.Set("language", "zh-CN")
		if withYear && year != "" {
			if mediaType == "tv" {
				q.Set("first_air_date_year", year)
			} else {
				q.Set("year", year)
			}
		}
		endpoint := fmt.Sprintf("https://api.themoviedb.org/3/search/%s?%s", mediaType, q.Encode())
		req, err := http.NewRequest("GET", endpoint, nil)
		if err != nil {
			return nil
		}
		req.Header.Set("User-Agent", "HK1-Organizer/1.0")
		resp, err := httpClient.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  [WARN] TMDB search failed for %q: %v\n", query, err)
			return nil
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != 200 {
			return nil
		}
		var data struct {
			Results []struct {
				Name         string `json:"name"`
				Title        string `json:"title"`
				FirstAirDate string `json:"first_air_date"`
				ReleaseDate  string `json:"release_date"`
				GenreIDs     []int  `json:"genre_ids"`
			} `json:"results"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil || len(data.Results) == 0 {
			return nil
		}
		top := data.Results[0]
		name := top.Name
		if name == "" {
			name = top.Title
		}
		date := top.FirstAirDate
		if date == "" {
			date = top.ReleaseDate
		}
		yr := ""
		if len(date) >= 4 {
			yr = date[:4]
		}
		isAnime := false
		for _, g := range top.GenreIDs {
			if g == 16 {
				isAnime = true
				break
			}
		}
		return &mediaHit{Name: sanitizeFilename(name), Year: yr, IsAnime: isAnime, Source: "tmdb"}
	}

	if hit := doReq(true); hit != nil {
		return hit
	}
	if year != "" {
		return doReq(false)
	}
	return nil
}

func searchBangumi(query, token string) *mediaHit {
	if query == "" {
		return nil
	}
	bodyBytes, _ := json.Marshal(map[string]any{
		"keyword": query,
		"filter":  map[string]any{"type": []int{2}},
	})
	req, err := http.NewRequest("POST", "https://api.bgm.tv/v0/search/subjects", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "lastcyh/hk1-organizer (https://github.com/lastcyh/rclone-gphotos-oot)")
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "  [WARN] Bangumi search failed for %q: %v\n", query, err)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		return nil
	}
	var data struct {
		Data []struct {
			Name   string `json:"name"`
			NameCN string `json:"name_cn"`
			Date   string `json:"date"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil || len(data.Data) == 0 {
		return nil
	}
	top := data.Data[0]
	name := top.NameCN
	if name == "" {
		name = top.Name
	}
	yr := ""
	if len(top.Date) >= 4 {
		yr = top.Date[:4]
	}
	return &mediaHit{Name: sanitizeFilename(name), Year: yr, IsAnime: true, Source: "bangumi"}
}

func resolveTarget(filename string, env map[string]string) (string, parsedInfo) {
	p := parseFilename(filename)
	if p.Title == "" {
		return "", p
	}
	tmdbKey := env["TMDB_API_KEY"]
	bgmToken := env["BANGUMI_TOKEN"]

	if p.HasEp {
		hit := searchTMDB(p.Title, "tv", tmdbKey, p.Year)
		if hit == nil {
			hit = searchBangumi(p.Title, bgmToken)
		}
		if hit == nil || hit.Name == "" {
			return "", p
		}
		cat := "电视剧"
		if hit.IsAnime {
			cat = "番剧"
		}
		folder := hit.Name
		if hit.Year != "" {
			folder = fmt.Sprintf("%s (%s)", hit.Name, hit.Year)
		}
		s := p.Season
		if s <= 0 {
			s = 1
		}
		dst := fmt.Sprintf("%s/%s/Season %d/%s - S%02dE%02d%s", cat, folder, s, hit.Name, s, p.Episode, p.Ext)
		return dst, p
	}

	hit := searchTMDB(p.Title, "movie", tmdbKey, p.Year)
	if hit == nil {
		hit = searchBangumi(p.Title, bgmToken)
	}
	if hit == nil || hit.Name == "" {
		return "", p
	}
	cat := "电影"
	if hit.IsAnime {
		cat = "番剧电影"
	}
	folder := hit.Name
	if hit.Year != "" {
		folder = fmt.Sprintf("%s (%s)", hit.Name, hit.Year)
	}
	dst := fmt.Sprintf("%s/%s/%s%s", cat, folder, folder, p.Ext)
	return dst, p
}

func runRclone(args ...string) (string, error) {
	fullArgs := append([]string{"--config", rcloneConf, "--cache-dir", rcloneCache}, args...)
	cmd := exec.Command(rcloneBin, fullArgs...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		return out.String(), fmt.Errorf("%v: %s", err, strings.TrimSpace(errBuf.String()))
	}
	return out.String(), nil
}

func backupDB() {
	if _, err := os.Stat(dbPath); err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(backupPath), 0755)
	// Prefer sqlite3 online backup if available, fallback to file copy
	if _, err := exec.LookPath("sqlite3"); err == nil {
		_ = exec.Command("sqlite3", dbPath, fmt.Sprintf(".backup '%s'", backupPath)).Run()
		return
	}
	src, err := os.Open(dbPath)
	if err != nil {
		return
	}
	defer func() { _ = src.Close() }()
	dst, err := os.Create(backupPath)
	if err != nil {
		return
	}
	defer func() { _ = dst.Close() }()
	_, _ = io.Copy(dst, src)
}

func main() {
	env := loadEnv()

	if len(os.Args) >= 2 && os.Args[1] == "--test" {
		for _, fn := range os.Args[2:] {
			dst, p := resolveTarget(fn, env)
			fmt.Printf("INPUT : %s\nPARSED: %+v\n", fn, p)
			if dst == "" {
				fmt.Printf("TARGET: (UNMATCHED -> %s)\n\n", unsortedDir)
			} else {
				fmt.Printf("TARGET: %s\n\n", dst)
			}
		}
		return
	}

	out, err := runRclone("lsjson", "--files-only", fmt.Sprintf("gphotos:%s", inboxDir))
	if err != nil {
		fmt.Fprintf(os.Stderr, "[ERR] lsjson failed: %v\n", err)
		os.Exit(1)
	}

	var files []struct {
		Name string `json:"Name"`
	}
	if err := json.Unmarshal([]byte(out), &files); err != nil || len(files) == 0 {
		return
	}

	movedAny := false
	for _, f := range files {
		ext := strings.ToLower(filepath.Ext(f.Name))
		if !videoExts[ext] {
			continue
		}
		dst, p := resolveTarget(f.Name, env)
		srcRemote := fmt.Sprintf("gphotos:%s/%s", inboxDir, f.Name)
		var dstRemote string
		if dst != "" {
			dstRemote = fmt.Sprintf("gphotos:%s", dst)
			fmt.Printf("[ORGANIZE] %s/%s  -->  %s\n", inboxDir, f.Name, dst)
		} else {
			dstRemote = fmt.Sprintf("gphotos:%s/%s", unsortedDir, f.Name)
			fmt.Printf("[UNSORTED] %s/%s  -->  %s/%s (parsed=%+v)\n", inboxDir, f.Name, unsortedDir, f.Name, p)
		}
		if _, err := runRclone("moveto", srcRemote, dstRemote); err != nil {
			fmt.Fprintf(os.Stderr, "[ERR] moveto failed: %v\n", err)
		} else {
			movedAny = true
		}
	}

	if movedAny {
		backupDB()
		fmt.Println("[OK] SQLite local_tree backup updated.")
	}
}
