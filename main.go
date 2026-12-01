package main

import (
	"bufio"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func main() {
	url := flag.String("url", "", "Page URL to scrape")
	quality := flag.String("quality", "720", "Preferred quality (1080, 720, 480, 240)")
	download := flag.Bool("download", false, "Download the video")
	output := flag.String("output", "/data/download", "Output directory")
	proxy := flag.String("proxy", "", "Proxy URL, e.g. socks5h://127.0.0.1:1080 (default: HTTPS_PROXY env)")
	startFlag := flag.String("start", "", "Where to start, e.g. 1:30:00, 90m or 5400 (seconds)")
	durationFlag := flag.String("duration", "", "How much to download, same formats as -start (default: to the end)")
	flag.Parse()

	start, err := parseTime(*startFlag)
	if err != nil {
		log.Fatalf("-start: %v", err)
	}
	duration, err := parseTime(*durationFlag)
	if err != nil {
		log.Fatalf("-duration: %v", err)
	}
	if *durationFlag != "" && duration == 0 {
		log.Fatal("-duration must be more than 0")
	}

	if *proxy != "" {
		os.Setenv("HTTPS_PROXY", *proxy)
		os.Setenv("HTTP_PROXY", *proxy)
	}

	if *url == "" {
		fmt.Fprintln(os.Stderr, "Usage: jsonscrape -url <URL> [-quality 720] [-download] [-output /data/download] [-proxy socks5h://127.0.0.1:1080] [-start 1:30:00] [-duration 30m]")
		os.Exit(1)
	}

	if *download {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			log.Fatal("ffmpeg not found in PATH (needed to merge segments). Install it and open a new terminal.")
		}
	}

	entries := fetchMediaDefinitions(*url)
	if len(entries) == 0 {
		log.Fatal("No media definitions found")
	}

	if !*download {
		out, _ := json.MarshalIndent(entries, "", "  ")
		fmt.Println(string(out))
		return
	}

	// The page hands out different CDN links on each load and some of them are
	// dead from certain networks (HTTP 410), so retry with a freshly loaded page.
	const maxAttempts = 10
	var q, referer string
	var segmentURLs []string
	var seconds []float64
	for attempt := 1; ; attempt++ {
		var target map[string]interface{}
		target, q = pickQuality(entries, *quality)

		// Embedded players expect their own page as the Referer.
		referer, _ = target["referer"].(string)
		if referer == "" {
			referer = *url
		}

		videoURL, _ := target["videoUrl"].(string)
		var err error
		var height string
		segmentURLs, seconds, height, err = resolveSegments(videoURL, referer, *quality)
		if err == nil {
			if q == "auto" && height != "" {
				q = height
			}
			break
		}
		if attempt == maxAttempts {
			log.Fatalf("Download failed after %d attempts: %v", maxAttempts, err)
		}
		fmt.Fprintf(os.Stderr, "Playlist unavailable (%v), reloading page for new links (attempt %d/%d)\n", err, attempt, maxAttempts)
		time.Sleep(2 * time.Second)
		entries = fetchMediaDefinitions(*url)
	}

	label := q
	if _, err := strconv.Atoi(q); err == nil {
		label += "p"
	}

	var leadIn float64
	if start > 0 || duration > 0 {
		segmentURLs, leadIn, err = selectRange(segmentURLs, seconds, start, duration)
		if err != nil {
			log.Fatal(err)
		}
		label += fmt.Sprintf("_from%ds", int(start.Seconds()))
		if duration > 0 {
			label += fmt.Sprintf("_for%ds", int(duration.Seconds()))
		}
	}

	// The segment folder is named after the page, quality and time range (not
	// the current time), so running the same command again resumes an
	// interrupted download.
	timestamp := time.Now().Unix()
	pageHash := fmt.Sprintf("%x", sha1.Sum([]byte(*url)))[:8]
	segDir := fmt.Sprintf("%s/.segs_%s_%s", *output, label, pageHash)
	os.MkdirAll(segDir, 0755)

	if err := downloadSegments(segmentURLs, referer, segDir); err != nil {
		log.Fatalf("Download failed: %v", err)
	}

	// Merge segments into MP4
	outFile := fmt.Sprintf("%s/video_%s_%d.mp4", *output, label, timestamp)
	if start > 0 || duration > 0 {
		merged := segDir + "/merged.mp4"
		if err = mergeSegments(segDir, merged); err == nil {
			err = trim(merged, outFile, leadIn, duration)
		}
	} else {
		err = mergeSegments(segDir, outFile)
	}
	if err != nil {
		log.Fatalf("Merge failed: %v (segments kept in %s)", err, segDir)
	}

	os.RemoveAll(segDir)

	fi, _ := os.Stat(outFile)
	fmt.Fprintf(os.Stderr, "Saved to %s (%.1f MB)\n", outFile, float64(fi.Size())/1024/1024)
	fmt.Println(outFile)
}

// pickQuality returns the entry matching the wanted quality, or the first entry
// if there is no match, along with the entry's quality label.
func pickQuality(entries []map[string]interface{}, want string) (map[string]interface{}, string) {
	for _, e := range entries {
		if q, _ := e["quality"].(string); q == want {
			return e, q
		}
	}
	q, _ := entries[0]["quality"].(string)
	if q != "auto" {
		fmt.Fprintf(os.Stderr, "Quality %s not found, using %s\n", want, q)
	}
	return entries[0], q
}

// newClient returns an HTTP/1.1-only client that honours the proxy settings.
// The site rejects Go's default HTTP/2 client with a 403.
func newClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:        http.ProxyFromEnvironment,
			TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
		},
	}
}

func fetchMediaDefinitions(pageURL string) []map[string]interface{} {
	client := newClient(30 * time.Second)
	req, err := http.NewRequest("GET", pageURL, nil)
	if err != nil {
		log.Fatalf("request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cookie", "accessAgeDisclaimerPH=1; platform=pc")

	resp, err := doWithRetry(client, req)
	if err != nil {
		log.Fatalf("fetch: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Fatalf("read: %v", err)
	}

	// Locate "var flashvars_<id> = " and decode the JSON object that follows,
	// letting the decoder find where the object ends.
	flashRe := regexp.MustCompile(`var\s+flashvars_\d+\s*=\s*`)
	loc := flashRe.FindStringIndex(string(body))
	if loc == nil {
		if entries, ok := embedPlayerEntries(string(body)); ok {
			return entries
		}
		page := string(body)
		if entries, ok := iframePlayerEntries(client, resp.Request.URL, page); ok {
			return entries
		}
		if strings.Contains(page, "cf_chl_opt") || strings.Contains(page, "Attention Required! | Cloudflare") {
			log.Fatalf("%s is protected by a Cloudflare bot check (HTTP %d); jsonscrape can't download from it",
				resp.Request.URL.Host, resp.StatusCode)
		}
		dumpFile := "jsonscrape_debug.html"
		os.WriteFile(dumpFile, body, 0644)
		log.Fatalf("Could not find flashvars in page (HTTP %d, %d bytes, final URL %s). Page saved to %s",
			resp.StatusCode, len(body), resp.Request.URL, dumpFile)
	}

	var flashvars map[string]interface{}
	if err := json.NewDecoder(strings.NewReader(string(body[loc[1]:]))).Decode(&flashvars); err != nil {
		log.Fatalf("Failed to parse flashvars: %v", err)
	}

	md, ok := flashvars["mediaDefinitions"].([]interface{})
	if !ok {
		log.Fatal("No mediaDefinitions found")
	}

	var filtered []map[string]interface{}
	for _, item := range md {
		obj, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		q := obj["quality"]
		switch v := q.(type) {
		case string:
			if v == "" {
				continue
			}
		case []interface{}:
			if len(v) == 0 {
				continue
			}
		}
		filtered = append(filtered, obj)
	}
	return filtered
}

// embedRe matches the player iframe URL in a Next.js page payload, where the
// quotes may be backslash-escaped: "embedUrl":"https://<host>/video/<code>".
var embedRe = regexp.MustCompile(`embedUrl\\?"\s*:\s*\\?"(https?://[^"\\]+/video/[^"\\]+)`)

// embedPlayerEntries handles pages that load the video in an embedded player
// (e.g. missavtv.com). The player calls <embedUrl>/resolve, which returns the
// HLS URL either plainly or XOR-obfuscated. It reports false if the page has
// no such player.
func embedPlayerEntries(page string) ([]map[string]interface{}, bool) {
	m := embedRe.FindStringSubmatch(page)
	if m == nil {
		return nil, false
	}
	embedURL := m[1]

	req, err := http.NewRequest("GET", embedURL+"/resolve", nil)
	if err != nil {
		log.Fatalf("request: %v", err)
	}
	req.Header.Set("Referer", embedURL)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	resp, err := doWithRetry(newClient(30*time.Second), req)
	if err != nil {
		log.Fatalf("resolve player: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Fatalf("resolve player: HTTP %d from %s", resp.StatusCode, req.URL.Host)
	}

	var res struct {
		Title         string `json:"title"`
		Source        string `json:"source"`
		Error         string `json:"error"`
		EmbedURL      string `json:"embedUrl"`
		HlsURL        string `json:"hlsUrl"`
		ObfuscatedURL string `json:"obfuscatedUrl"`
		XorKey        string `json:"xorKey"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		log.Fatalf("resolve player: bad response: %v", err)
	}
	if res.Error != "" {
		log.Fatalf("resolve player: %s", res.Error)
	}

	streamURL := res.HlsURL
	if res.ObfuscatedURL != "" && res.XorKey != "" {
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(res.ObfuscatedURL, "="))
		if err != nil {
			log.Fatalf("resolve player: decode stream URL: %v", err)
		}
		for i := range raw {
			raw[i] ^= res.XorKey[i%len(res.XorKey)]
		}
		streamURL = string(raw)
	}
	if streamURL == "" {
		if res.EmbedURL != "" {
			log.Fatalf("This video is only available through a third-party player (%s, source %q), which jsonscrape can't download from", res.EmbedURL, res.Source)
		}
		log.Fatal("resolve player: no stream URL in response")
	}

	// The stream URL may be a path on the embed host.
	base, _ := url.Parse(embedURL)
	ref, err := url.Parse(streamURL)
	if err != nil {
		log.Fatalf("resolve player: bad stream URL: %v", err)
	}

	return []map[string]interface{}{{
		"format":   "hls",
		"quality":  "auto",
		"title":    res.Title,
		"source":   res.Source,
		"videoUrl": base.ResolveReference(ref).String(),
		"referer":  embedURL,
	}}, true
}

var (
	iframeRe = regexp.MustCompile(`<iframe[^>]+src="([^"]*/embed[^"]*)"`)
	m3u8Re   = regexp.MustCompile(`https?://[^"'\s<>\\]+\.m3u8[^"'\s<>\\]*`)
)

// iframePlayerEntries handles pages whose player is an iframe on the same site
// with a plain HLS URL in it (e.g. hohoj.tv). It reports false if the page has
// no such player.
func iframePlayerEntries(client *http.Client, pageURL *url.URL, page string) ([]map[string]interface{}, bool) {
	for _, m := range iframeRe.FindAllStringSubmatch(page, -1) {
		ref, err := url.Parse(html.UnescapeString(m[1]))
		if err != nil {
			continue
		}
		embed := pageURL.ResolveReference(ref)
		if embed.Host != pageURL.Host {
			continue // ads are iframes too
		}

		req, err := http.NewRequest("GET", embed.String(), nil)
		if err != nil {
			continue
		}
		req.Header.Set("Referer", pageURL.String())
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		resp, err := doWithRetry(client, req)
		if err != nil {
			log.Fatalf("fetch player: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			log.Fatalf("read player: %v", err)
		}

		if stream := m3u8Re.FindString(string(body)); stream != "" {
			return []map[string]interface{}{{
				"format":   "hls",
				"quality":  "auto",
				"videoUrl": html.UnescapeString(stream),
				"referer":  embed.String(),
			}}, true
		}
	}
	return nil, false
}

func fetchM3U8(m3u8URL, referer string) (string, []string, error) {
	base, err := url.Parse(m3u8URL)
	if err != nil {
		return "", nil, err
	}
	body, err := getPlaylist(newClient(30*time.Second), m3u8URL, referer)
	if err != nil {
		return "", nil, err
	}

	var segments []string
	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		ref, err := url.Parse(line)
		if err != nil {
			return "", nil, fmt.Errorf("bad playlist entry %q: %v", line, err)
		}
		segments = append(segments, base.ResolveReference(ref).String())
	}

	return string(body), segments, scanner.Err()
}

func getPlaylist(client *http.Client, m3u8URL, referer string) ([]byte, error) {
	req, err := http.NewRequest("GET", m3u8URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	resp, err := doWithRetry(client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, req.URL.Host)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(body)), "#EXTM3U") {
		return nil, fmt.Errorf("not an m3u8 playlist (%d bytes)", len(body))
	}
	return body, nil
}

// parseTime reads a time given as [H:]MM:SS, a Go duration (90m, 1h30m) or plain
// seconds. An empty string is 0.
func parseTime(s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	var d time.Duration
	if strings.Contains(s, ":") {
		parts := strings.Split(s, ":")
		if len(parts) > 3 {
			return 0, fmt.Errorf("invalid time %q", s)
		}
		for i, p := range parts {
			n, err := strconv.ParseUint(p, 10, 16)
			if err != nil || (i > 0 && n > 59) {
				return 0, fmt.Errorf("invalid time %q", s)
			}
			d = d*60 + time.Duration(n)*time.Second
		}
		return d, nil
	}
	if n, err := strconv.ParseUint(s, 10, 31); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid time %q (use 1:30:00, 90m or seconds)", s)
	}
	return d, nil
}

// leadInSeconds is how much is fetched before -start. Segments don't have to
// begin on a keyframe, so the picture at the start point may need earlier ones.
const leadInSeconds = 12

// selectRange keeps the segments needed for the wanted time range, plus some
// before it. It also returns how many seconds into the first kept segment the
// range starts. A zero duration means up to the end.
func selectRange(urls []string, seconds []float64, start, duration time.Duration) ([]string, float64, error) {
	if len(seconds) != len(urls) {
		return nil, 0, fmt.Errorf("can't use -start/-duration: the playlist doesn't list a length for every segment")
	}
	from, to := start.Seconds(), start.Seconds()+duration.Seconds()
	first, last := -1, 0
	var pos, firstPos float64
	for i, length := range seconds {
		end := pos + length
		if first < 0 && end > from-leadInSeconds {
			first, firstPos = i, pos
		}
		if duration == 0 || pos < to {
			last = i
		}
		pos = end
	}
	if from >= pos {
		return nil, 0, fmt.Errorf("-start %v is past the end of the video (%v)", start, clock(pos))
	}
	if duration == 0 || to > pos {
		to = pos
	}
	fmt.Fprintf(os.Stderr, "Selected %v to %v of %v (segments %d-%d of %d)\n",
		clock(from), clock(to), clock(pos), first+1, last+1, len(urls))
	return urls[first : last+1], from - firstPos, nil
}

func clock(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second)).Round(time.Second)
}

// extinfSeconds returns the segment lengths listed in a media playlist.
func extinfSeconds(body string) []float64 {
	var seconds []float64
	for _, m := range extinfRe.FindAllStringSubmatch(body, -1) {
		n, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return nil
		}
		seconds = append(seconds, n)
	}
	return seconds
}

// resolveSegments follows the master playlist to the media playlist and
// returns the segment URLs and their lengths in seconds.
// It also returns the picked variant's height (e.g. "1080"), or "" if the playlist
// has no resolution info.
func resolveSegments(m3u8URL, referer, wantQuality string) ([]string, []float64, string, error) {
	var segmentURLs []string
	var seconds []float64
	var height string
	resolvedURL := m3u8URL

	for depth := 0; depth < 3; depth++ {
		body, lines, err := fetchM3U8(resolvedURL, referer)
		if err != nil {
			return nil, nil, "", fmt.Errorf("fetch m3u8 (depth %d): %v", depth, err)
		}

		if strings.Contains(body, "#EXT-X-STREAM-INF") {
			// Master playlist — follow the variant matching the wanted quality,
			// or the highest bandwidth one.
			if len(lines) == 0 {
				return nil, nil, "", fmt.Errorf("master playlist has no variants")
			}
			resolvedURL, height = pickVariant(body, lines, wantQuality)
			continue
		}

		// Media playlist — these are actual segments
		segmentURLs = lines
		seconds = extinfSeconds(body)
		break
	}

	if len(segmentURLs) == 0 {
		return nil, nil, "", fmt.Errorf("no segments found")
	}

	return segmentURLs, seconds, height, nil
}

var (
	extinfRe     = regexp.MustCompile(`(?m)^#EXTINF:([\d.]+)`)
	bandwidthRe  = regexp.MustCompile(`BANDWIDTH=(\d+)`)
	resolutionRe = regexp.MustCompile(`RESOLUTION=\d+x(\d+)`)
)

// pickVariant chooses a variant from a master playlist. urls are the
// playlist's URI lines, already resolved, in the order they appear.
func pickVariant(body string, urls []string, want string) (string, string) {
	type variant struct {
		url       string
		height    string
		bandwidth int
	}
	var variants []variant
	var pending *variant
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF"):
			v := variant{}
			if m := bandwidthRe.FindStringSubmatch(line); m != nil {
				v.bandwidth, _ = strconv.Atoi(m[1])
			}
			if m := resolutionRe.FindStringSubmatch(line); m != nil {
				v.height = m[1]
			}
			pending = &v
		case line != "" && !strings.HasPrefix(line, "#") && pending != nil:
			if len(variants) < len(urls) {
				pending.url = urls[len(variants)]
				variants = append(variants, *pending)
			}
			pending = nil
		}
	}
	if len(variants) == 0 {
		return urls[0], ""
	}

	best := variants[0]
	for _, v := range variants {
		if v.height != "" && v.height == want {
			best = v
			break
		}
		if v.bandwidth > best.bandwidth {
			best = v
		}
	}
	if len(variants) > 1 {
		var offered []string
		for _, v := range variants {
			offered = append(offered, v.height+"p")
		}
		fmt.Fprintf(os.Stderr, "Stream offers %s, using %sp\n", strings.Join(offered, ", "), best.height)
	}
	return best.url, best.height
}

func downloadSegments(segmentURLs []string, referer, segDir string) error {
	fmt.Fprintf(os.Stderr, "Found %d segments\n", len(segmentURLs))

	// Retries back off for ~30s in total so a dropped proxy tunnel has time to
	// reconnect before a segment is given up on.
	const maxTries = 6
	client := newClient(60 * time.Second)
	existing, failed := 0, 0

	for i, segURL := range segmentURLs {
		segFile := fmt.Sprintf("%s/seg_%05d.ts", segDir, i)
		if _, err := os.Stat(segFile); err == nil {
			existing++
			continue
		}

		var err error
		for try := 1; try <= maxTries; try++ {
			if err = downloadSegment(client, segURL, referer, segFile); err == nil {
				break
			}
			fmt.Fprintf(os.Stderr, "[Seg %d/%d] %v (try %d/%d)\n", i+1, len(segmentURLs), err, try, maxTries)
			if try < maxTries {
				time.Sleep(time.Duration(min(1<<(try-1), 8)) * time.Second)
			}
		}
		if err != nil {
			failed++
			fmt.Fprintf(os.Stderr, "[Seg %d/%d] FAILED after %d tries\n", i+1, len(segmentURLs), maxTries)
		}

		if (i+1)%50 == 0 || i == len(segmentURLs)-1 {
			fmt.Fprintf(os.Stderr, "[Seg %d/%d] done\n", i+1, len(segmentURLs))
		}
	}

	fmt.Fprintf(os.Stderr, "Downloaded %d/%d segments (%d resumed, %d failed)\n",
		len(segmentURLs)-existing-failed, len(segmentURLs), existing, failed)
	if failed > 0 {
		return fmt.Errorf("%d segments failed; run the same command again to resume (segments kept in %s)", failed, segDir)
	}
	return nil
}

// downloadSegment fetches one segment into a .part file and renames it into
// place only once complete, so an interrupted download is never mistaken for
// a finished segment on resume.
func downloadSegment(client *http.Client, segURL, referer, segFile string) error {
	req, err := http.NewRequest("GET", segURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	part := segFile + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, segFile)
}

func mergeSegments(segDir, outFile string) error {
	// Build concat list
	entries, err := os.ReadDir(segDir)
	if err != nil {
		return err
	}

	listFile := segDir + "/concat.txt"
	f, err := os.Create(listFile)
	if err != nil {
		return err
	}

	count := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "seg_") && strings.HasSuffix(e.Name(), ".ts") {
			fmt.Fprintf(f, "file '%s/%s'\n", segDir, e.Name())
			count++
		}
	}
	f.Close()

	fmt.Fprintf(os.Stderr, "Merging %d segments...\n", count)
	cmd := exec.Command("ffmpeg",
		// Look far enough ahead to find a keyframe when starting mid-video.
		"-analyzeduration", "60M",
		"-probesize", "200M",
		"-f", "concat",
		"-safe", "0",
		"-i", listFile,
		"-c", "copy",
		"-bsf:a", "aac_adtstoasc",
		"-y",
		outFile,
	)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// doWithRetry sends a request (without a body), retrying network errors with
// the same backoff as segment downloads so a reconnecting proxy tunnel is
// survived. HTTP error statuses are returned to the caller as-is.
func doWithRetry(client *http.Client, req *http.Request) (*http.Response, error) {
	const maxTries = 6
	var err error
	for try := 1; try <= maxTries; try++ {
		var resp *http.Response
		if resp, err = client.Do(req); err == nil {
			return resp, nil
		}
		if try < maxTries {
			fmt.Fprintf(os.Stderr, "%s: %v (try %d/%d), retrying\n", req.URL.Host, err, try, maxTries)
			time.Sleep(time.Duration(min(1<<(try-1), 8)) * time.Second)
		}
	}
	return nil, err
}

// trim copies the part of inFile that starts at the given second, without
// re-encoding. A zero duration means up to the end.
func trim(inFile, outFile string, start float64, duration time.Duration) error {
	args := []string{"-loglevel", "warning", "-ss", fmt.Sprintf("%.3f", start), "-i", inFile}
	if duration > 0 {
		args = append(args, "-t", fmt.Sprintf("%.3f", duration.Seconds()))
	}
	args = append(args, "-c", "copy", "-y", outFile)
	cmd := exec.Command("ffmpeg", args...)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
