package operations

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/WilliamBossard/Gens-Horizon/ipc"
	"github.com/WilliamBossard/Gens-Horizon/paths"
	"github.com/WilliamBossard/Gens-Horizon/providers"
	"github.com/WilliamBossard/Gens-Horizon/retry"
)

func Quota(args []string) {
	QuotaWithContext(context.Background(), args)
}

func QuotaWithContext(ctx context.Context, args []string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !retry.CheckConnectivity() {
		ipc.SendOffline("Internet indisponible.")
		return
	}

	settings := paths.LoadSettings()
	p, err := providers.GetProvider(settings)
	if err != nil {
		ipc.SendError("AUTH_KEYRING_ERROR", err.Error(), "")
		return
	}
	if p == nil {
		ipc.SendError("AUTH_EXPIRED", "Session expirée. Veuillez lier à nouveau votre compte depuis les paramètres.", "")
		return
	}

	retryOpts := retry.FromSettings(settings.MaxRetries, settings.RetryBaseDelay, "[quota]")

	var usedBytes, totalBytes int64
	var quotaErr error
	var listErr error
	var cloudFiles []providers.CloudFile

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		quotaErr = retry.Do(ctx, retryOpts, func() error {
			var qErr error
			usedBytes, totalBytes, qErr = p.GetQuota(ctx)
			return qErr
		})
	}()

	go func() {
		defer wg.Done()
		if cached, ok := providers.GetCachedCloudIndex(p.Name(), providers.DefaultCloudIndexTTL); ok {
			cloudFiles = cached
			return
		}
		listErr = retry.Do(ctx, retryOpts, func() error {
			var lErr error
			cloudFiles, lErr = p.ListFiles(ctx, "GensHorizon_")
			return lErr
		})
		if listErr == nil {
			deduped := providers.DeduplicateCloudFiles(cloudFiles)
			if len(deduped) == len(cloudFiles) {
				providers.SaveCloudIndexCache(p.Name(), deduped, true)
			} else {
				providers.SaveCloudIndexCache(p.Name(), cloudFiles, false)
			}
		}
	}()

	wg.Wait()

	if quotaErr != nil {
		ipc.SendError("QUOTA_ERROR", quotaErr.Error(), "")
		return
	}
	if listErr != nil {
		ipc.SendError("QUOTA_ERROR", listErr.Error(), "")
		return
	}

	var horizonUsed int64
	instanceMap := make(map[string]int64)
	deltaCountMap := make(map[string]int)

	for _, f := range cloudFiles {
		horizonUsed += f.Size
		var instName string
		isDelta := false

		if strings.HasPrefix(f.Name, PrefixBackup) {
			instName = strings.TrimSuffix(strings.TrimPrefix(f.Name, PrefixBackup), ".zip")
		} else if slug, _, ok := ParseDeltaFileName(f.Name); ok {
			instName = slug
			isDelta = true
		} else if strings.HasPrefix(f.Name, PrefixManifest) {
			instName = strings.TrimSuffix(strings.TrimPrefix(f.Name, PrefixManifest), ".json")
		} else if strings.HasPrefix(f.Name, PrefixMeta) {
			instName = strings.TrimSuffix(strings.TrimPrefix(f.Name, PrefixMeta), ".json")
		}

		if instName != "" {
			instanceMap[instName] += f.Size
			if isDelta {
				deltaCountMap[instName]++
			}
		}
	}

	instances := make([]ipc.QuotaInstance, 0, len(instanceMap))
	for name, bytes := range instanceMap {
		instances = append(instances, ipc.QuotaInstance{
			Name:       name,
			Bytes:      bytes,
			DeltaCount: deltaCountMap[name],
		})
	}

	sort.Slice(instances, func(i, j int) bool {
		return instances[i].Bytes > instances[j].Bytes
	})

	ipc.Send(ipc.QuotaMessage{
		Type:         "QUOTA",
		Provider:     settings.Provider,
		UsedBytes:    usedBytes,
		TotalBytes:   totalBytes,
		HorizonUsed:  horizonUsed,
		HorizonBytes: horizonUsed,
		Instances:    instances,
	})
}
