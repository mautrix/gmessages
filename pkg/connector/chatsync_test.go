package connector

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	up "go.mau.fi/util/configupgrade"
	"gopkg.in/yaml.v3"

	"go.mau.fi/mautrix-gmessages/pkg/libgm/gmproto"
)

var (
	inbox   = gmproto.ListConversationsRequest_INBOX
	archive = gmproto.ListConversationsRequest_ARCHIVE
)

func upgradeAndParseConfig(t *testing.T, input string) *Config {
	t.Helper()
	output, err := up.DoBytes([]byte(input), up.MergeUpgraders(ExampleConfig, up.SimpleUpgrader(upgradeConfig)))
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, yaml.Unmarshal(output, &cfg))
	return &cfg
}

func TestConfigSyncCountDefaults(t *testing.T) {
	cfg := upgradeAndParseConfig(t, "displayname_template: '{{.FullName}}'\n")
	assert.Equal(t, 25, cfg.InitialChatSyncCount)
	assert.Equal(t, 0, cfg.InitialArchiveSyncCount)
	assert.Equal(t, []folderSyncLimit{{inbox, 25}}, cfg.recentSyncFolders())
	assert.Empty(t, cfg.initialSyncFolders())
}

func TestConfigSyncCountsUpgradeKeepsValues(t *testing.T) {
	cfg := upgradeAndParseConfig(t, "initial_chat_sync_count: 100\ninitial_archive_sync_count: -1\n")
	assert.Equal(t, 100, cfg.InitialChatSyncCount)
	assert.Equal(t, -1, cfg.InitialArchiveSyncCount)
}

func TestSyncFolders(t *testing.T) {
	for _, tc := range []struct {
		name    string
		inbox   int
		archive int
		recent  []folderSyncLimit
		initial []folderSyncLimit
	}{
		{"no inbox", 0, 0, nil, nil},
		{"small inbox count", 10, 0, []folderSyncLimit{{inbox, 10}}, nil},
		{"large inbox count", 100, 0, []folderSyncLimit{{inbox, 25}}, []folderSyncLimit{{inbox, 100}}},
		{"all inbox", -1, 0, []folderSyncLimit{{inbox, 25}}, []folderSyncLimit{{inbox, -1}}},
		{"small counts", 10, 5, []folderSyncLimit{{inbox, 10}, {archive, 5}}, nil},
		{"large archive count", 25, 50, []folderSyncLimit{{inbox, 25}, {archive, 25}}, []folderSyncLimit{{archive, 50}}},
		{"everything", -1, -1, []folderSyncLimit{{inbox, 25}, {archive, 25}}, []folderSyncLimit{{inbox, -1}, {archive, -1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{InitialChatSyncCount: tc.inbox, InitialArchiveSyncCount: tc.archive}
			assert.Equal(t, tc.recent, cfg.recentSyncFolders())
			assert.Equal(t, tc.initial, cfg.initialSyncFolders())
		})
	}
}

type fakeConversationList struct {
	folders  map[gmproto.ListConversationsRequest_Folder]int
	requests []*gmproto.ListConversationsRequest
	failAt   int
}

func (f *fakeConversationList) list(_ context.Context, req *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error) {
	f.requests = append(f.requests, req)
	if f.failAt > 0 && len(f.requests) == f.failAt {
		return nil, errors.New("phone not responding")
	}
	start := 0
	if req.GetCursor() != nil {
		_, _ = fmt.Sscanf(req.GetCursor().GetLastItemID(), "%d", &start)
	}
	total := f.folders[req.GetFolder()]
	end := min(start+int(req.GetCount()), total)
	resp := &gmproto.ListConversationsResponse{}
	for i := start; i < end; i++ {
		resp.Conversations = append(resp.Conversations, &gmproto.Conversation{
			ConversationID: fmt.Sprintf("%s-%d", req.GetFolder(), i),
		})
	}
	if end < total {
		resp.Cursor = &gmproto.Cursor{LastItemID: fmt.Sprintf("%d", end)}
	}
	return resp, nil
}

func collectPages(ctx context.Context, list listConversationsFunc, folder gmproto.ListConversationsRequest_Folder, limit int) ([]*gmproto.Conversation, error) {
	var convs []*gmproto.Conversation
	for page, err := range listConversationPages(ctx, list, folder, limit, chatListPageSize, 0) {
		if err != nil {
			return convs, err
		}
		convs = append(convs, page...)
	}
	return convs, nil
}

func requestCounts(reqs []*gmproto.ListConversationsRequest) []int64 {
	counts := make([]int64, len(reqs))
	for i, req := range reqs {
		counts[i] = req.GetCount()
	}
	return counts
}

func TestListConversationPagesLimit(t *testing.T) {
	fake := &fakeConversationList{folders: map[gmproto.ListConversationsRequest_Folder]int{archive: 200}}
	convs, err := collectPages(context.Background(), fake.list, archive, 60)
	require.NoError(t, err)
	require.Len(t, convs, 60)
	assert.Equal(t, "ARCHIVE-0", convs[0].GetConversationID())
	assert.Equal(t, "ARCHIVE-59", convs[59].GetConversationID())
	assert.Equal(t, []int64{25, 25, 10}, requestCounts(fake.requests))
	for _, req := range fake.requests {
		assert.Equal(t, archive, req.GetFolder())
	}
}

func TestListConversationPagesUnlimited(t *testing.T) {
	fake := &fakeConversationList{folders: map[gmproto.ListConversationsRequest_Folder]int{inbox: 92}}
	convs, err := collectPages(context.Background(), fake.list, inbox, -1)
	require.NoError(t, err)
	assert.Len(t, convs, 92)
	assert.Equal(t, []int64{25, 25, 25, 25}, requestCounts(fake.requests))
}

func TestListConversationPagesFolderSmallerThanLimit(t *testing.T) {
	fake := &fakeConversationList{folders: map[gmproto.ListConversationsRequest_Folder]int{archive: 4}}
	convs, err := collectPages(context.Background(), fake.list, archive, 100)
	require.NoError(t, err)
	assert.Len(t, convs, 4)
	assert.Len(t, fake.requests, 1)
}

func TestListConversationPagesStopsOnRepeatedCursor(t *testing.T) {
	var calls int
	list := func(_ context.Context, req *gmproto.ListConversationsRequest) (*gmproto.ListConversationsResponse, error) {
		calls++
		return &gmproto.ListConversationsResponse{
			Conversations: []*gmproto.Conversation{{ConversationID: fmt.Sprint(calls)}},
			Cursor:        &gmproto.Cursor{LastItemID: "same"},
		}, nil
	}
	convs, err := collectPages(context.Background(), list, inbox, -1)
	require.NoError(t, err)
	assert.Len(t, convs, 2)
	assert.Equal(t, 2, calls)
}

func TestListConversationPagesError(t *testing.T) {
	fake := &fakeConversationList{folders: map[gmproto.ListConversationsRequest_Folder]int{inbox: 100}, failAt: 2}
	_, err := collectPages(context.Background(), fake.list, inbox, -1)
	assert.ErrorContains(t, err, "failed to list INBOX conversations")
}

func TestListRecentConversations(t *testing.T) {
	fake := &fakeConversationList{folders: map[gmproto.ListConversationsRequest_Folder]int{inbox: 92, archive: 4}}
	convs, err := listRecentConversations(context.Background(), fake.list, (&Config{InitialChatSyncCount: 25}).recentSyncFolders())
	require.NoError(t, err)
	assert.Len(t, convs, 25)
	require.Len(t, fake.requests, 1)
	assert.Equal(t, inbox, fake.requests[0].GetFolder())

	fake.requests = nil
	convs, err = listRecentConversations(context.Background(), fake.list, (&Config{InitialChatSyncCount: 10, InitialArchiveSyncCount: 2}).recentSyncFolders())
	require.NoError(t, err)
	assert.Len(t, convs, 12)
	assert.Equal(t, []int64{10, 2}, requestCounts(fake.requests))
	assert.Equal(t, archive, fake.requests[1].GetFolder())

	fake.requests = nil
	convs, err = listRecentConversations(context.Background(), fake.list, (&Config{}).recentSyncFolders())
	require.NoError(t, err)
	assert.Empty(t, convs)
	assert.Empty(t, fake.requests)
}
