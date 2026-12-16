package config

import "testing"

func TestValidAssetLinks(t *testing.T) {
	ok := `[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"org.kysecurity.calendar","sha256_cert_fingerprints":["00:11"]}}]`
	if err := validAssetLinks(ok); err != nil {
		t.Fatalf("valid statements refused: %v", err)
	}
	for name, raw := range map[string]string{
		"malformed": `[{`, "object": `{}`, "empty array": `[]`, "null element": `[null]`,
		"no relation": `[{"target":{"namespace":"android_app"}}]`, "no target": `[{"relation":["x"]}]`,
		"string element": `["x"]`, "valid then null": ok[:len(ok)-1] + `,null]`,
		"blank relation": `[{"relation":[""],"target":{"namespace":"android_app"}}]`,
		"null relation":  `[{"relation":[null],"target":{"namespace":"android_app"}}]`,
	} {
		if validAssetLinks(raw) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
