package operations

import (
	"strconv"
	"strings"
)

// unixMilliThreshold discrimine un horodatage Unix en millisecondes (>= 1e12, soit après
// septembre 2001) d'un numéro de séquence petit entier. Sert à distinguer les deux formats
// de noms delta : le format récent "<slug>_<unixMilli>_<seq>" et le format historique
// "<slug>_<unixMilli>".
const unixMilliThreshold int64 = 1_000_000_000_000

// ParseDeltaFileName extrait strictement le slug d'instance et l'horodatage numérique
// (unixMilli) d'un nom d'archive delta de la forme "GensHorizon_Delta_<slug>_<unixMilli>_<seq>.zip"
// (format récent, généré par upload.go) ou "GensHorizon_Delta_<slug>_<unixMilli>.zip" (historique).
// Contrairement à strings.HasPrefix, cette fonction empêche toute collision lorsqu'un
// slug d'instance est préfixe d'un autre (ex. "Minecraft_1_21" vs "Minecraft_1_21_Fabric").
//
// Le dernier segment n'est pas forcément l'horodatage : dans le format récent c'est un petit
// numéro de séquence, et l'horodatage est l'avant-dernier segment. Se fier au seul dernier nombre
// (LastIndex) ferait passer "<slug>_<unixMilli>_<seq>" pour un slug "<slug>_<unixMilli>" avec
// ts=seq, ce qui empêche MatchDeltaForInstance de reconnaître ces deltas (sync les ignorait).
func ParseDeltaFileName(name string) (slug string, ts int64, ok bool) {
	if !strings.HasPrefix(name, PrefixDelta) || !strings.HasSuffix(name, ".zip") {
		return "", 0, false
	}
	stripped := strings.TrimSuffix(strings.TrimPrefix(name, PrefixDelta), ".zip")
	parts := strings.Split(stripped, "_")
	if len(parts) < 2 {
		return "", 0, false
	}
	lastNum, errLast := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if errLast != nil || lastNum <= 0 {
		return "", 0, false
	}
	// Format récent "<slug>_<unixMilli>_<seq>" : dernier segment = petit seq, avant-dernier = horodatage.
	if lastNum <= unixMilliThreshold && len(parts) >= 3 {
		if prevNum, errPrev := strconv.ParseInt(parts[len(parts)-2], 10, 64); errPrev == nil && prevNum > unixMilliThreshold {
			slug = strings.Join(parts[:len(parts)-2], "_")
			if slug != "" {
				return slug, prevNum, true
			}
		}
	}
	// Format historique "<slug>_<unixMilli>" : dernier segment = horodatage.
	slug = strings.Join(parts[:len(parts)-1], "_")
	if slug == "" {
		return "", 0, false
	}
	return slug, lastNum, true
}

// MatchDeltaForInstance vérifie strictement qu'un nom d'archive delta appartient
// exactement à safeInst et retourne son horodatage numérique.
func MatchDeltaForInstance(name, safeInst string) (ts int64, ok bool) {
	slug, parsedTs, valid := ParseDeltaFileName(name)
	if !valid || slug != safeInst {
		return 0, false
	}
	return parsedTs, true
}
