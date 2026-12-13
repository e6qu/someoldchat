package store

import (
	"cmp"
	"slices"
	"strings"

	"github.com/sameoldchat/sameoldchat/internal/domain"
)

// FollowedThreadsPage applies the same order and cursor in every store.
// Compare the position recorded when the page was read, so a thread that
// gains a reply or disappears need not still occupy its old position.
func FollowedThreadsPage(threads []domain.FollowedThread, request domain.PageRequest) (domain.FollowedThreadPage, error) {
	if err := CheckAscendingPage(request); err != nil {
		return domain.FollowedThreadPage{}, err
	}
	position, err := domain.DecodePairCursor(request.Cursor)
	if err != nil {
		return domain.FollowedThreadPage{}, err
	}
	var after domain.FollowedThread
	if request.Cursor != "" {
		if position.First[0] != '0' && position.First[0] != '1' {
			return domain.FollowedThreadPage{}, domain.ErrInvalidCursor
		}
		if position.First[0] == '1' {
			after.UnreadReplies = 1
		}
		after.LastReplyAt, err = domain.StoredTime(position.First[1:]).Time()
		root, channel, found := strings.Cut(position.Second, "\x00")
		after.Root, after.Conversation = domain.MessageTimestamp(root), domain.ConversationID(channel)
		if _, parseErr := domain.ParseMessageTimestamp(after.Root); err != nil || !found || channel == "" || parseErr != nil {
			return domain.FollowedThreadPage{}, domain.ErrInvalidCursor
		}
	}
	compare := func(a, b domain.FollowedThread) int {
		if (a.UnreadReplies > 0) != (b.UnreadReplies > 0) {
			if a.UnreadReplies > 0 {
				return -1
			}
			return 1
		}
		return cmp.Or(b.LastReplyAt.Compare(a.LastReplyAt), cmp.Compare(b.Root, a.Root), cmp.Compare(b.Conversation, a.Conversation))
	}
	slices.SortFunc(threads, compare)
	if request.Cursor != "" {
		for len(threads) > 0 && compare(threads[0], after) <= 0 {
			threads = threads[1:]
		}
	}
	limit := min(request.Limit, 200)
	if len(threads) <= limit {
		return domain.FollowedThreadPage{Threads: threads}, nil
	}
	last := threads[limit-1]
	group := "0"
	if last.UnreadReplies > 0 {
		group = "1"
	}
	cursor, err := domain.NewPairCursor(group+string(domain.NewStoredTime(last.LastReplyAt)), string(last.Root)+"\x00"+string(last.Conversation))
	if err != nil {
		return domain.FollowedThreadPage{}, err
	}
	return domain.FollowedThreadPage{Threads: threads[:limit], HasMore: true, NextCursor: cursor}, nil
}
