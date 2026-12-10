package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/WilliamBossard/Gens-Horizon/auth"
	"github.com/WilliamBossard/Gens-Horizon/config"
	"github.com/WilliamBossard/Gens-Horizon/ipc"
	"github.com/WilliamBossard/Gens-Horizon/retry"
)

type GoogleProvider struct {
	tokenData   auth.TokenData
	creds       config.ProviderConfig
	tokenPath   string
	client      *http.Client
	mu          sync.Mutex
	refreshCall *tokenRefreshCall
}

func NewGoogleProvider(tokenData auth.TokenData, creds config.ProviderConfig, tokenPath string) *GoogleProvider {
	return &GoogleProvider{
		tokenData: tokenData,
		creds:     creds,
		tokenPath: tokenPath,
		client:    NewPooledClient(60 * time.Second),
	}
}

func (g *GoogleProvider) Name() string {
	return "google"
}

func (g *GoogleProvider) getAccessToken() (string, error) {
	g.mu.Lock()
	needsRefresh := g.tokenData.AccessToken == "" || (g.tokenData.ExpiryDate > 0 && time.Now().UnixMilli() > (g.tokenData.ExpiryDate-60000))
	if !needsRefresh {
		tok := g.tokenData.AccessToken
		g.mu.Unlock()
		return tok, nil
	}
	return g.doSingleflightRefreshLocked()
}

func (g *GoogleProvider) doSingleflightRefreshLocked() (string, error) {
	if call := g.refreshCall; call != nil {
		g.mu.Unlock()
		<-call.done
		return call.token, call.err
	}
	refreshTok := g.tokenData.RefreshToken
	call := &tokenRefreshCall{done: make(chan struct{})}
	g.refreshCall = call
	g.mu.Unlock()

	if refreshTok == "" {
		err := errors.New("aucun refresh_token disponible")
		g.mu.Lock()
		g.refreshCall = nil
		g.mu.Unlock()
		call.err = err
		close(call.done)
		return "", err
	}

	form := url.Values{
		"client_id":     {g.creds.ClientID},
		"client_secret": {g.creds.ClientSecret},
		"refresh_token": {refreshTok},
		"grant_type":    {"refresh_token"},
	}

	var newTok string
	var refreshErr error
	req, err := http.NewRequestWithContext(baseContext(), "POST", "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		refreshErr = fmt.Errorf("erreur création requête refresh token : %w", err)
	} else {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := g.client.Do(req)
		if err != nil {
			refreshErr = fmt.Errorf("erreur requête refresh token : %w", err)
		} else {
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				refreshErr = newProviderHTTPError("échec rafraîchissement token", resp, bodyBytes)
			} else {
				var res struct {
					AccessToken  string `json:"access_token"`
					ExpiresIn    int64  `json:"expires_in"`
					RefreshToken string `json:"refresh_token"`
				}
				if uErr := json.Unmarshal(bodyBytes, &res); uErr != nil {
					refreshErr = uErr
				} else {
					g.mu.Lock()
					g.tokenData.AccessToken = res.AccessToken
					g.tokenData.ExpiryDate = time.Now().UnixMilli() + (res.ExpiresIn * 1000)
					if res.RefreshToken != "" {
						g.tokenData.RefreshToken = res.RefreshToken
					}
					tokCopy := g.tokenData
					g.refreshCall = nil
					g.mu.Unlock()

					if eErr := auth.EncryptToken(g.tokenPath, tokCopy); eErr != nil {
						ipc.Logf("[google] Échec sauvegarde token rafraîchi : %v", eErr)
					}
					newTok = res.AccessToken
					call.token = newTok
					close(call.done)
					return newTok, nil
				}
			}
		}
	}

	g.mu.Lock()
	g.refreshCall = nil
	g.mu.Unlock()
	call.err = refreshErr
	close(call.done)
	return "", refreshErr
}

func (g *GoogleProvider) refreshTokenIfStale(failedToken string) (string, error) {
	g.mu.Lock()
	if g.tokenData.AccessToken != "" && g.tokenData.AccessToken != failedToken {
		tok := g.tokenData.AccessToken
		g.mu.Unlock()
		return tok, nil
	}
	return g.doSingleflightRefreshLocked()
}

func (g *GoogleProvider) doRequest(req *http.Request) (*http.Response, error) {
	tok, err := g.getAccessToken()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		newTok, err := g.refreshTokenIfStale(tok)
		if err != nil {
			return nil, err
		}
		if req.GetBody != nil {
			newBody, bErr := req.GetBody()
			if bErr != nil {
				return nil, bErr
			}
			req.Body = newBody
		}
		req.Header.Set("Authorization", "Bearer "+newTok)
		return g.client.Do(req)
	}

	return resp, nil
}

func (g *GoogleProvider) ListFiles(ctx context.Context, nameContains string) ([]CloudFile, error) {
	if ctx == nil {
		ctx = baseContext()
	}
	var files []CloudFile
	var pageToken string
	maxPages := 100

	for page := 0; page < maxPages; page++ {
		params := url.Values{
			"spaces":   {"appDataFolder"},
			"fields":   {"nextPageToken, files(id, name, modifiedTime, size)"},
			"pageSize": {"1000"},
		}
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		queries := []string{"trashed = false"}
		if nameContains != "" {
			escaped := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(nameContains)
			queries = append(queries, fmt.Sprintf("name contains '%s'", escaped))
		}
		params.Set("q", strings.Join(queries, " and "))

		reqURL := "https://www.googleapis.com/drive/v3/files?" + params.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, err
		}

		resp, err := g.doRequest(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusOK {
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_ = resp.Body.Close()
			return nil, newProviderHTTPError("[google] listFiles", resp, bodyBytes)
		}

		var res struct {
			NextPageToken string `json:"nextPageToken"`
			Files         []struct {
				ID           string `json:"id"`
				Name         string `json:"name"`
				ModifiedTime string `json:"modifiedTime"`
				Size         string `json:"size"`
			} `json:"files"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 16*1024*1024)).Decode(&res)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}

		for _, f := range res.Files {
			modTime, _ := time.Parse(time.RFC3339, f.ModifiedTime)
			size, _ := strconv.ParseInt(f.Size, 10, 64)
			files = append(files, CloudFile{
				ID:           f.ID,
				Name:         f.Name,
				ModifiedTime: modTime,
				Size:         size,
			})
		}

		pageToken = res.NextPageToken
		if pageToken == "" {
			break
		}
	}

	if pageToken != "" {
		return nil, fmt.Errorf("%w : google listFiles exceeded %d pages", ErrListingTruncated, maxPages)
	}

	return files, nil
}

func (g *GoogleProvider) DownloadFile(ctx context.Context, fileID string, destPath string, onProgress func(pct int), totalSize int64) error {
	if ctx == nil {
		ctx = baseContext()
	}
	escapedID := url.PathEscape(fileID)
	buildURL := func(confirm bool) string {
		u := fmt.Sprintf("https://www.googleapis.com/drive/v3/files/%s?alt=media", escapedID)
		if confirm {
			u += "&acknowledgeAbuse=true"
		}
		return u
	}

	dlClient := streamingClient(g.client)
	var confirmAbuseMu sync.Mutex
	confirmAbuse := false

	buildRangeReq := func(token string, confirm bool, start, end int64) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildURL(confirm), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if end >= start {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		} else if start > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
		}
		return req, nil
	}

	return downloadSmartWithContext(ctx, destPath, totalSize, onProgress, func(start, end int64) (*http.Response, error) {
		tok, err := g.getAccessToken()
		if err != nil {
			return nil, err
		}

		confirmAbuseMu.Lock()
		useConfirm := confirmAbuse
		confirmAbuseMu.Unlock()

		req, err := buildRangeReq(tok, useConfirm, start, end)
		if err != nil {
			return nil, err
		}

		resp, err := dlClient.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusUnauthorized {
			_ = resp.Body.Close()
			newTok, rErr := g.refreshTokenIfStale(tok)
			if rErr != nil {
				return nil, rErr
			}
			tok = newTok
			req, err = buildRangeReq(tok, useConfirm, start, end)
			if err != nil {
				return nil, err
			}
			resp, err = dlClient.Do(req)
			if err != nil {
				return nil, err
			}
		}

		contentType := resp.Header.Get("Content-Type")
		isAbusePrompt := resp.StatusCode == http.StatusOK && (strings.Contains(contentType, "text/html") || (strings.Contains(contentType, "application/json") && !strings.Contains(contentType, "octet")))
		if !isAbusePrompt && resp.StatusCode == http.StatusForbidden && !useConfirm {
			peekBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
			peekStr := string(peekBytes)
			if strings.Contains(peekStr, "cannotDownloadAbuseFile") || strings.Contains(peekStr, "acknowledgeAbuse") {
				isAbusePrompt = true
			} else {
				origBody := resp.Body
				resp.Body = struct {
					io.Reader
					io.Closer
				}{
					Reader: io.MultiReader(bytes.NewReader(peekBytes), origBody),
					Closer: origBody,
				}
			}
		}
		if isAbusePrompt {
			_ = resp.Body.Close()
			confirmAbuseMu.Lock()
			confirmAbuse = true
			confirmAbuseMu.Unlock()

			req, err = buildRangeReq(tok, true, start, end)
			if err != nil {
				return nil, err
			}
			resp, err = dlClient.Do(req)
			if err != nil {
				return nil, err
			}
		}

		return resp, nil
	})
}

func (g *GoogleProvider) DownloadJSON(ctx context.Context, fileID string, target any) error {
	if ctx == nil {
		ctx = baseContext()
	}
	reqURL := fmt.Sprintf("https://www.googleapis.com/drive/v3/files/%s?alt=media", url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return err
	}

	resp, err := g.doRequest(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return newProviderHTTPError("[google] downloadJSON", resp, b)
	}

	return json.NewDecoder(io.LimitReader(resp.Body, 16*1024*1024)).Decode(target)
}

func (g *GoogleProvider) UploadZip(ctx context.Context, name string, srcPath string, existingID string, onProgress func(pct int)) (string, error) {
	if ctx == nil {
		ctx = baseContext()
	}
	info, err := os.Stat(srcPath)
	if err != nil {
		return "", err
	}
	fileSize := info.Size()

	sessKey := computeUploadSessionKey("google", name, srcPath, fileSize)
	var uploadURL string
	var offset int64
	if cachedURL, ok := loadUploadSession(sessKey); ok {
		parsedCached, pErr := url.Parse(cachedURL)
		cachedHost := ""
		if parsedCached != nil {
			cachedHost = strings.ToLower(parsedCached.Hostname())
		}
		if pErr == nil && parsedCached.Scheme == "https" && (strings.HasSuffix(cachedHost, ".googleapis.com") || cachedHost == "googleapis.com") {
			uploadClient := clientWithTimeout(g.client, 5*time.Minute)
			if serverOffset, completedBody, qErr := queryGoogleUploadOffset(ctx, uploadClient, cachedURL, fileSize); qErr == nil {
				if completedBody != nil {
					var res struct {
						ID string `json:"id"`
					}
					if err := json.Unmarshal(completedBody, &res); err == nil && res.ID != "" {
						clearUploadSession(sessKey)
						InvalidateCloudIndexCache()
						if onProgress != nil {
							onProgress(100)
						}
						return res.ID, nil
					}
				}
				if serverOffset >= 0 && serverOffset < fileSize {
					uploadURL = cachedURL
					offset = serverOffset
				}
			} else {
				clearUploadSession(sessKey)
			}
		}
	}

	if uploadURL == "" {
		initMethod := "POST"
		initURL := "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&fields=id,name,size,modifiedTime"
		if existingID != "" {
			initMethod = "PATCH"
			initURL = fmt.Sprintf("https://www.googleapis.com/upload/drive/v3/files/%s?uploadType=resumable&fields=id,name,size,modifiedTime", url.PathEscape(existingID))
		}

		metadata := map[string]any{"name": name}
		if existingID == "" {
			metadata["parents"] = []string{"appDataFolder"}
		}
		metaBytes, _ := json.Marshal(metadata)

		req, err := http.NewRequestWithContext(ctx, initMethod, initURL, bytes.NewReader(metaBytes))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		req.Header.Set("X-Upload-Content-Type", "application/zip")
		req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(fileSize, 10))

		resp, err := g.doRequest(req)
		if err != nil {
			return "", err
		}
		errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			return "", newProviderHTTPError("[google] initiation upload resumable échouée", resp, errBytes)
		}

		uploadURL = resp.Header.Get("Location")
		if uploadURL == "" {
			return "", errors.New("[google] aucune URL d'upload retournée")
		}

		// Validation de sécurité de l'URL d'upload
		parsedU, err := url.Parse(uploadURL)
		host := ""
		if parsedU != nil {
			host = strings.ToLower(parsedU.Hostname())
		}
		if err != nil || parsedU.Scheme != "https" || (!strings.HasSuffix(host, ".googleapis.com") && host != "googleapis.com") {
			return "", fmt.Errorf("[google] sécurité : URL d'upload suspecte %s", uploadURL)
		}
		saveUploadSession(sessKey, uploadURL, 5*24*time.Hour)
	}

	// Upload par blocs (chunks de 8 Mo = multiple de 256 Ko requis par Google Drive)
	const googleChunkSize = int64(8 * 1024 * 1024)

	file, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer file.Close()

	uploadClient := clientWithTimeout(g.client, 5*time.Minute)

	if fileSize == 0 {
		var fileID string
		opts := retry.DefaultOptions()
		opts.Label = "[google] uploadZip empty"
		err := retry.Do(ctx, opts, func() error {
			putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, http.NoBody)
			if err != nil {
				return err
			}
			putReq.ContentLength = 0
			putResp, err := uploadClient.Do(putReq)
			if err != nil {
				return err
			}
			defer putResp.Body.Close()
			respBytes, _ := io.ReadAll(io.LimitReader(putResp.Body, 1<<20))
			if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusCreated {
				return newProviderHTTPError("[google] échec upload ZIP vide", putResp, respBytes)
			}
			var res struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(respBytes, &res); err != nil {
				return err
			}
			fileID = res.ID
			return nil
		})
		if err != nil {
			return "", err
		}
		clearUploadSession(sessKey)
		InvalidateCloudIndexCache()
		if onProgress != nil {
			onProgress(100)
		}
		return fileID, nil
	}

	var processed int64
	lastPct := -1

	for offset < fileSize {
		remaining := fileSize - offset
		chunkLen := googleChunkSize
		if remaining < chunkLen {
			chunkLen = remaining
		}

		var chunkDone bool
		var lastErr error
		maxAttempts := effectiveMaxRetries()
		sleptRetryAfter := false

		for attempt := 0; attempt < maxAttempts; attempt++ {
			if attempt > 0 && !sleptRetryAfter {
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(time.Duration(attempt*1500) * time.Millisecond):
				}
			}
			sleptRetryAfter = false
			if attempt > 0 {
				if serverOffset, completedBody, qErr := queryGoogleUploadOffset(ctx, uploadClient, uploadURL, fileSize); qErr == nil {
					if completedBody != nil {
						var res struct {
							ID string `json:"id"`
						}
						if err := json.Unmarshal(completedBody, &res); err == nil && res.ID != "" {
							clearUploadSession(sessKey)
							InvalidateCloudIndexCache()
							if onProgress != nil {
								onProgress(100)
							}
							return res.ID, nil
						}
					}
					if serverOffset >= 0 && serverOffset <= fileSize {
						offset = serverOffset
						remaining = fileSize - offset
						if remaining <= 0 {
							if files, lErr := g.ListFiles(ctx, name); lErr == nil {
								for _, f := range files {
									if f.Name == name && f.ID != "" {
										clearUploadSession(sessKey)
										InvalidateCloudIndexCache()
										if onProgress != nil {
											onProgress(100)
										}
										return f.ID, nil
									}
								}
							}
							lastErr = errors.New("[google] upload déjà complet côté serveur mais ID de fichier introuvable")
							continue
						}
						chunkLen = googleChunkSize
						if remaining < chunkLen {
							chunkLen = remaining
						}
					}
				}
			}

			if _, err := file.Seek(offset, io.SeekStart); err != nil {
				return "", err
			}
			processed = offset

			pr := &ProgressReader{
				Reader:     io.LimitReader(file, chunkLen),
				TotalSize:  fileSize,
				Processed:  &processed,
				LastPct:    &lastPct,
				OnProgress: onProgress,
			}

			putResp, cleanup, err := doUploadWithIdleTimeoutWithContext(ctx, uploadClient, http.MethodPut, uploadURL, pr, chunkLen, func(r *http.Request) {
				r.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+chunkLen-1, fileSize))
			})
			if err != nil {
				lastErr = err
				continue
			}

			respBytes, _ := io.ReadAll(io.LimitReader(putResp.Body, 1<<20))
			_ = putResp.Body.Close()
			cleanup()

			// 308 Resume Incomplete : chunk validé par Google Drive
			if putResp.StatusCode == http.StatusPermanentRedirect {
				if nextOff := parseGoogleRangeHeader(putResp.Header.Get("Range")); nextOff > offset {
					offset = nextOff
				} else {
					offset += chunkLen
				}
				chunkDone = true
				break
			}

			// 200 OK ou 201 Created : upload complet terminé
			if putResp.StatusCode == http.StatusOK || putResp.StatusCode == http.StatusCreated {
				var res struct {
					ID   string `json:"id"`
					Size string `json:"size"`
				}
				if err := json.Unmarshal(respBytes, &res); err != nil {
					return "", err
				}
				clearUploadSession(sessKey)
				InvalidateCloudIndexCache()
				if onProgress != nil {
					onProgress(100)
				}
				return res.ID, nil
			}

			lastErr = newProviderHTTPError("[google] échec upload chunk", putResp, respBytes)
			if putResp.StatusCode == http.StatusNotFound || putResp.StatusCode == http.StatusGone || putResp.StatusCode == http.StatusUnauthorized {
				clearUploadSession(sessKey)
			}
			if putResp.StatusCode >= 400 && putResp.StatusCode < 500 && putResp.StatusCode != http.StatusTooManyRequests {
				return "", lastErr
			}
			if putResp.StatusCode == http.StatusTooManyRequests || putResp.StatusCode == http.StatusServiceUnavailable {
				if ra := retry.ParseRetryAfter(putResp.Header.Get("Retry-After")); ra > 0 {
					if wErr := waitChunkRetryAfter(ctx, putResp, 0); wErr != nil {
						return "", wErr
					}
					sleptRetryAfter = true
				}
			}
		}

		if !chunkDone {
			if lastErr != nil {
				return "", lastErr
			}
			return "", errors.New("[google] échec inattendu lors de l'upload par blocs")
		}
	}

	return "", errors.New("[google] upload terminé sans réponse finale du serveur")
}

func parseGoogleRangeHeader(rangeHdr string) int64 {
	// Format attendu : "bytes=0-8388607"
	if !strings.HasPrefix(rangeHdr, "bytes=") {
		return -1
	}
	parts := strings.Split(strings.TrimPrefix(rangeHdr, "bytes="), "-")
	if len(parts) != 2 {
		return -1
	}
	endByte, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || endByte < 0 {
		return -1
	}
	return endByte + 1
}

func queryGoogleUploadOffset(ctx context.Context, client *http.Client, uploadURL string, totalSize int64) (int64, []byte, error) {
	if ctx == nil {
		ctx = baseContext()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, http.NoBody)
	if err != nil {
		return -1, nil, err
	}
	req.ContentLength = 0
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", totalSize))

	resp, err := client.Do(req)
	if err != nil {
		return -1, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		return totalSize, body, nil
	}
	if resp.StatusCode == http.StatusPermanentRedirect {
		nextOff := parseGoogleRangeHeader(resp.Header.Get("Range"))
		if nextOff < 0 {
			return 0, nil, nil
		}
		return nextOff, nil, nil
	}
	return -1, nil, fmt.Errorf("status %d", resp.StatusCode)
}

func (g *GoogleProvider) UploadJSON(ctx context.Context, name string, data any, existingID string) (string, error) {
	if ctx == nil {
		ctx = baseContext()
	}
	jsonBytes, err := json.Marshal(data)
	if err != nil {
		return "", err
	}

	method := "POST"
	reqURL := "https://www.googleapis.com/upload/drive/v3/files?uploadType=multipart"
	if existingID != "" {
		method = "PATCH"
		reqURL = fmt.Sprintf("https://www.googleapis.com/upload/drive/v3/files/%s?uploadType=multipart", url.PathEscape(existingID))
	}

	metadata := map[string]any{"name": name}
	if existingID == "" {
		metadata["parents"] = []string{"appDataFolder"}
	}
	metaBytes, _ := json.Marshal(metadata)

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// Part 1 : Metadata
	h := make(textproto.MIMEHeader)
	h.Set("Content-Type", "application/json; charset=UTF-8")
	part1, err := writer.CreatePart(h)
	if err != nil {
		return "", err
	}
	_, _ = part1.Write(metaBytes)

	// Part 2 : JSON Content
	h2 := make(textproto.MIMEHeader)
	h2.Set("Content-Type", "application/json")
	part2, err := writer.CreatePart(h2)
	if err != nil {
		return "", err
	}
	_, _ = part2.Write(jsonBytes)
	_ = writer.Close()

	req, err := http.NewRequestWithContext(ctx, method, reqURL, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", fmt.Sprintf("multipart/related; boundary=%s", writer.Boundary()))

	resp, err := g.doRequest(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", newProviderHTTPError("[google] uploadJSON", resp, respBytes)
	}

	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &res); err != nil {
		return "", fmt.Errorf("[google] parsing réponse uploadJSON : %w", err)
	}
	InvalidateCloudIndexCache()
	return res.ID, nil
}

func (g *GoogleProvider) DeleteFile(ctx context.Context, fileID string) error {
	if ctx == nil {
		ctx = baseContext()
	}
	reqURL := fmt.Sprintf("https://www.googleapis.com/drive/v3/files/%s", url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, reqURL, nil)
	if err != nil {
		return err
	}
	resp, err := g.doRequest(req)
	if err != nil {
		return err
	}
	errBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return newProviderHTTPError("[google] deleteFile", resp, errBytes)
	}
	InvalidateCloudIndexCache()
	return nil
}

// RenameFile renomme un fichier staging sur Google Drive puis supprime l'éventuelle ancienne version cible.
func (g *GoogleProvider) RenameFile(ctx context.Context, fileID string, newName string, existingTargetID string) (string, error) {
	if ctx == nil {
		ctx = baseContext()
	}
	reqURL := fmt.Sprintf("https://www.googleapis.com/drive/v3/files/%s?fields=id,name", url.PathEscape(fileID))
	metaBytes, _ := json.Marshal(map[string]any{"name": newName})

	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, reqURL, bytes.NewReader(metaBytes))
	if err != nil {
		return "", err
	}
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(metaBytes)), nil
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")

	resp, err := g.doRequest(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if resp.StatusCode != http.StatusOK {
		return "", newProviderHTTPError("[google] renameFile", resp, respBytes)
	}

	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &res); err != nil {
		ipc.Logf("[google] avertissement parsing réponse renameFile : %v", err)
	}
	promotedID := res.ID
	if promotedID == "" {
		promotedID = fileID
	}

	if existingTargetID != "" && existingTargetID != promotedID {
		if delErr := g.DeleteFile(ctx, existingTargetID); delErr != nil && !errors.Is(delErr, ErrNotFound) {
			ipc.Logf("[google] avertissement : suppression ancienne cible %s après promotion échouée : %v", existingTargetID, delErr)
		}
	}

	InvalidateCloudIndexCache()
	return promotedID, nil
}

func (g *GoogleProvider) GetQuota(ctx context.Context) (int64, int64, error) {
	if ctx == nil {
		ctx = baseContext()
	}
	reqURL := "https://www.googleapis.com/drive/v3/about?fields=storageQuota"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return 0, 0, err
	}
	resp, err := g.doRequest(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if resp.StatusCode != http.StatusOK {
		return 0, 0, newProviderHTTPError("[google] getQuota", resp, bodyBytes)
	}

	var res struct {
		StorageQuota struct {
			Usage string `json:"usage"`
			Limit string `json:"limit"`
		} `json:"storageQuota"`
	}
	if err := json.Unmarshal(bodyBytes, &res); err != nil {
		return 0, 0, err
	}

	used, _ := strconv.ParseInt(res.StorageQuota.Usage, 10, 64)
	total, _ := strconv.ParseInt(res.StorageQuota.Limit, 10, 64)
	return used, total, nil
}

// GetFileModifiedTime récupère le timestamp serveur d'un fichier Google Drive par son ID.
func (g *GoogleProvider) GetFileModifiedTime(ctx context.Context, fileID string) (time.Time, error) {
	if ctx == nil {
		ctx = baseContext()
	}
	if fileID == "" {
		return time.Time{}, fmt.Errorf("[google] getFileModifiedTime: fileID vide")
	}
	reqURL := fmt.Sprintf("https://www.googleapis.com/drive/v3/files/%s?fields=modifiedTime", url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := g.doRequest(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if resp.StatusCode == http.StatusNotFound {
		return time.Time{}, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, newProviderHTTPError("[google] getFileModifiedTime", resp, bodyBytes)
	}

	var res struct {
		ModifiedTime string `json:"modifiedTime"`
	}
	if err := json.Unmarshal(bodyBytes, &res); err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339, res.ModifiedTime)
}
