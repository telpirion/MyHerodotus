package ai

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/vartanbeno/go-reddit/v2/reddit"
)

const (
	subredditName  = "travel"
	maxRedditChars = 8000
	redditTimeout  = 15 * time.Second
)

func getRedditPosts(ctx context.Context, location string) (string, error) {
	location = strings.TrimSpace(location)
	if location == "" {
		return "", fmt.Errorf("reddit: location is required")
	}

	reqCtx, cancel := context.WithTimeout(ctx, redditTimeout)
	defer cancel()

	client, err := reddit.NewReadonlyClient()
	if err != nil {
		return "", err
	}

	posts, _, err := client.Subreddit.SearchPosts(reqCtx, location, subredditName, &reddit.ListPostSearchOptions{
		ListPostOptions: reddit.ListPostOptions{
			ListOptions: reddit.ListOptions{
				Limit: 5,
			},
			Time: "all",
		},
	})
	if err != nil {
		return "", err
	}

	var b strings.Builder
	for _, post := range posts {
		if strings.TrimSpace(post.Body) == "" {
			continue
		}
		var entry string
		postAndComments, _, err := client.Post.Get(reqCtx, post.ID)
		if err != nil || postAndComments == nil || len(postAndComments.Comments) == 0 || postAndComments.Comments[0] == nil {
			entry = fmt.Sprintf("Title: %s\nPost: %s\n\n", post.Title, post.Body)
		} else {
			entry = fmt.Sprintf("Title: %s\nPost: %s\nTop Comment: %s\n\n", post.Title, post.Body, postAndComments.Comments[0].Body)
		}
		if b.Len()+len(entry) > maxRedditChars {
			remaining := maxRedditChars - b.Len()
			if remaining > 0 {
				b.WriteString(entry[:remaining])
			}
			break
		}
		b.WriteString(entry)
	}

	if b.Len() == 0 {
		return "No relevant r/travel posts were found for that location.", nil
	}
	return b.String(), nil
}
