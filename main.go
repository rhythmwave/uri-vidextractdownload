package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

func main() {
	url := flag.String("url", "", "Page URL to scrape")
	quality := flag.String("quality", "720", "Preferred quality (1080, 720, 480, 240)")
	download := flag.Bool("download", false, "Download the video")
	output := flag.String("output", "/data/download", "Output directory")
	flag.Parse()

	if *url == "" {
		fmt.Fprintln(os.Stderr, "Usage: jsonscrape -url <URL> [-quality 720] [-download] [-output /data/download]")
		os.Exit(1)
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

	// Pick best quality match
	var target map[string]interface{}
	for _, e := range entries {
		q, _ := e["quality"].(string)
		if q == *quality {
			target = e
			break
		}
	}
	if target == nil {
		target = entries[0]
		q, _ := target["quality"].(string)
		fmt.Fprintf(os.Stderr, "Quality %s not found, using %s\n", *quality, q)
	}

	videoURL, _ := target["videoUrl"].(string)
	q, _ := target["quality"].(string)

	timestamp := time.Now().Unix()
	segDir := fmt.Sprintf("%s/.segs_%sp_%d", *output, q, timestamp)
	os.MkdirAll(segDir, 0755)

	err := downloadSegments(videoURL, *url, segDir)
	if err != nil {
		log.Fatalf("Download failed: %v", err)
	}

	// Merge segments into MP4
	outFile := fmt.Sprintf("%s/video_%sp_%d.mp4", *output, q, timestamp)
	err = mergeSegments(segDir, outFile)
	if err != nil {
		log.Fatalf("Merge failed: %v", err)
	}

	os.RemoveAll(segDir)

	fi, _ := os.Stat(outFile)
	fmt.Fprintf(os.Stderr, "Saved to %s (%.1f MB)\n", outFile, float64(fi.Size())/1024/1024)
	fmt.Println(outFile)
}

func fetchMediaDefinitions(pageURL string) []map[string]interface{} {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequest("GET", pageURL, nil)
	if err != nil {
		log.Fatalf("request: %v", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	resp, err := client.Do(req)
	if err != nil {
		log.Fatalf("fetch: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Fatalf("read: %v", err)
	}

	flashRe := regexp.MustCompile(`var flashvars_\d+\s*=\s*(\{.*?\})\s*;\s*var player_mp4_seek`)
	m := flashRe.FindStringSubmatch(string(body))
	if m == nil {
		log.Fatal("Could not find flashvars in page")
	}

	raw := strings.ReplaceAll(m[1], `\/`, "/")
	var flashvars map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &flashvars); err != nil {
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

func fetchM3U8(m3u8URL, referer string) (string, []string, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	req, err := http.NewRequest("GET", m3u8URL, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := client.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, err
	}

	var segments []string
	baseURL := m3u8URL[:strings.LastIndex(m3u8URL, "/")+1]

	scanner := bufio.NewScanner(strings.NewReader(string(body)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "http") {
			segments = append(segments, line)
		} else {
			segments = append(segments, baseURL+line)
		}
	}

	return string(body), segments, scanner.Err()
}

func downloadSegments(m3u8URL, referer, segDir string) error {
	// Better approach: fetch and resolve m3u8 chain ourselves
	// First fetch the URL, if it's a master playlist follow to variant
	var segmentURLs []string
	resolvedURL := m3u8URL

	for depth := 0; depth < 3; depth++ {
		body, lines, err := fetchM3U8(resolvedURL, referer)
		if err != nil {
			return fmt.Errorf("fetch m3u8 (depth %d): %v", depth, err)
		}

		if strings.Contains(body, "#EXT-X-STREAM-INF") {
			// Master playlist — follow first variant
			baseURL := resolvedURL[:strings.LastIndex(resolvedURL, "/")+1]
			for _, line := range lines {
				if strings.HasPrefix(line, "http") {
					resolvedURL = line
				} else if line != "" {
					resolvedURL = baseURL + line
				}
				if resolvedURL != m3u8URL || strings.HasPrefix(line, "http") {
					break
				}
			}
			continue
		}

		// Media playlist — these are actual segments
		segmentURLs = lines
		break
	}

	if len(segmentURLs) == 0 {
		return fmt.Errorf("no segments found")
	}

	fmt.Fprintf(os.Stderr, "Found %d segments\n", len(segmentURLs))

	client := &http.Client{Timeout: 60 * time.Second}
	existing := 0

	for i, segURL := range segmentURLs {
		segFile := fmt.Sprintf("%s/seg_%05d.ts", segDir, i)
		if _, err := os.Stat(segFile); err == nil {
			existing++
			continue
		}

		var downloaded bool
		for retry := 0; retry < 3; retry++ {
			req, err := http.NewRequest("GET", segURL, nil)
			if err != nil {
				break
			}
			req.Header.Set("Referer", referer)
			req.Header.Set("User-Agent", "Mozilla/5.0")

			resp, err := client.Do(req)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[Seg %d/%d] Error: %v (retry %d)\n", i+1, len(segmentURLs), err, retry+1)
				time.Sleep(time.Second)
				continue
			}

			if resp.StatusCode != 200 {
				resp.Body.Close()
				fmt.Fprintf(os.Stderr, "[Seg %d/%d] HTTP %d (retry %d)\n", i+1, len(segmentURLs), resp.StatusCode, retry+1)
				time.Sleep(time.Second)
				continue
			}

			f, err := os.Create(segFile)
			if err != nil {
				resp.Body.Close()
				break
			}
			io.Copy(f, resp.Body)
			f.Close()
			resp.Body.Close()
			downloaded = true
			break
		}

		if !downloaded {
			fmt.Fprintf(os.Stderr, "[Seg %d/%d] FAILED after 3 retries\n", i+1, len(segmentURLs))
		}

		if (i+1)%50 == 0 || i == len(segmentURLs)-1 {
			fmt.Fprintf(os.Stderr, "[Seg %d/%d] done\n", i+1, len(segmentURLs))
		}
	}

	fmt.Fprintf(os.Stderr, "Downloaded %d/%d segments (%d resumed)\n", len(segmentURLs)-existing, len(segmentURLs), existing)
	return nil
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
