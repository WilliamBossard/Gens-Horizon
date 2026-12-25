package operations

import "testing"

func TestMatchDeltaForInstance_NoPrefixCollision(t *testing.T) {
	ts, ok := MatchDeltaForInstance("GensHorizon_Delta_Minecraft_1_21_1700000000000.zip", "Minecraft_1_21")
	if !ok || ts != 1700000000000 {
		t.Fatalf("expected match for Minecraft_1_21 with ts=1700000000000, got ok=%v ts=%d", ok, ts)
	}

	if _, ok := MatchDeltaForInstance("GensHorizon_Delta_Minecraft_1_21_Fabric_1700000000000.zip", "Minecraft_1_21"); ok {
		t.Fatalf("unexpected prefix collision: Minecraft_1_21_Fabric delta matched Minecraft_1_21")
	}

	ts2, ok2 := MatchDeltaForInstance("GensHorizon_Delta_Minecraft_1_21_Fabric_1700000000000.zip", "Minecraft_1_21_Fabric")
	if !ok2 || ts2 != 1700000000000 {
		t.Fatalf("expected match for Minecraft_1_21_Fabric, got ok=%v ts=%d", ok2, ts2)
	}

	if _, _, ok := ParseDeltaFileName("GensHorizon_Delta_NoTimestamp.zip"); ok {
		t.Fatalf("expected invalid delta filename without numeric timestamp to fail")
	}
}

func TestMatchDeltaForInstance_WithSeqSuffix(t *testing.T) {
	// Format récent "<slug>_<unixMilli>_<seq>" : le seq ne doit pas être pris pour l'horodatage.
	// Bug history : sync utilisait MatchDeltaForInstance et ignorait ces deltas (répondait
	// "UP_TO_DATE" alors que le Cloud était plus récent).
	ts, ok := MatchDeltaForInstance("GensHorizon_Delta_GensBien_1798208682338_1.zip", "GensBien")
	if !ok || ts != 1798208682338 {
		t.Fatalf("expected match for GensBien with ts=1798208682338, got ok=%v ts=%d", ok, ts)
	}

	// Le delta appartient à "GensBien", pas au slug mal parsé "<slug>_<unixMilli>".
	if _, ok := MatchDeltaForInstance("GensHorizon_Delta_GensBien_1798208682338_1.zip", "GensBien_1798208682338"); ok {
		t.Fatalf("unexpected match: seq delta must not match the misparsed slug")
	}

	// Seq multi-chiffres + slug contenant des underscores.
	ts2, ok2 := MatchDeltaForInstance("GensHorizon_Delta_my_pack_1798208682338_42.zip", "my_pack")
	if !ok2 || ts2 != 1798208682338 {
		t.Fatalf("expected match for my_pack with ts=1798208682338, got ok=%v ts=%d", ok2, ts2)
	}

	// Format historique "<slug>_<unixMilli>" toujours supporté.
	ts3, ok3 := MatchDeltaForInstance("GensHorizon_Delta_GensBien_1796584152579.zip", "GensBien")
	if !ok3 || ts3 != 1796584152579 {
		t.Fatalf("expected legacy match for GensBien with ts=1796584152579, got ok=%v ts=%d", ok3, ts3)
	}
}
