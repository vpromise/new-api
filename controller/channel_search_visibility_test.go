package controller

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestChannelSearchUsesOnlyVisibleFields(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	private := model.Channel{Name: "private-route", Key: "fixture-private-key", BaseURL: common.GetPointer("https://example.test/?token=private-query"), Group: "default", Models: "m", Tag: common.GetPointer("private")}
	public := model.Channel{Name: "public-route", BaseURL: common.GetPointer("https://public-host.test/relay"), Group: "default", Models: "m", Tag: common.GetPointer("public")}
	require.NoError(t, db.Create(&private).Error)
	require.NoError(t, db.Create(&public).Error)
	for _, tc := range []struct {
		term string
		tag  string
	}{
		{"fixture-private-key", ""},
		{"private-query", ""},
		{"private-route", "private"},
		{"public-host", "public"},
	} {
		t.Run(tc.term, func(t *testing.T) {
			channels, err := model.SearchChannels(tc.term, "default", "m", false)
			require.NoError(t, err)
			tags, err := model.SearchTags(tc.term, "default", "m", false)
			require.NoError(t, err)
			if tc.tag == "" {
				require.Empty(t, channels)
				require.Empty(t, tags)
				return
			}
			require.Len(t, channels, 1)
			require.Equal(t, tc.tag, *channels[0].Tag)
			require.Empty(t, channels[0].Key)
			require.Len(t, tags, 1)
			require.Equal(t, tc.tag, *tags[0])
		})
	}
}
