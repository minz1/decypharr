package usenet

import (
	"context"
	"errors"
	"sync"

	"github.com/sirrobot01/decypharr/internal/nntp"
)

type Article struct {
	Meta nntp.YencMetadata
	Data []byte
}

type Articles interface {
	Fetch(ctx context.Context, messageID string) (Article, nntp.Answer, error)
	Stat(ctx context.Context, messageID string) (nntp.Answer, error)
}

type nntpArticles struct {
	client *nntp.Client
}

func NewNNTPArticles(client *nntp.Client) Articles { return nntpArticles{client: client} }

func (n nntpArticles) Fetch(ctx context.Context, messageID string) (Article, nntp.Answer, error) {
	var article Article
	answer, err := n.client.ExecuteArticle(ctx, nntp.WorkloadDownload, func(conn *nntp.Connection) error {
		data, metadata, fetchErr := conn.GetDecodedBodyWithMetadata(messageID)
		if fetchErr != nil {
			return fetchErr
		}
		if metadata == nil {
			return errors.New("the article has no yEnc header")
		}
		article = Article{Meta: *metadata, Data: data}
		return nil
	})
	return article, answer, err
}

func (n nntpArticles) Stat(ctx context.Context, messageID string) (nntp.Answer, error) {
	_, _, answer, err := n.client.Stat(ctx, nntp.WorkloadDownload, messageID)
	return answer, err
}

const cacheLimit = 64 << 20

type session struct {
	articles Articles
	slots    chan struct{}

	mu     sync.Mutex
	cache  map[string]Article
	cached int
}

func newSession(articles Articles, connections int) *session {
	return &session{articles: articles, slots: make(chan struct{}, max(connections, 1)), cache: map[string]Article{}}
}

func (s *session) lookup(messageID string) (Article, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	article, found := s.cache[messageID]
	return article, found
}

func (s *session) keep(messageID string, article Article) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, found := s.cache[messageID]; found || s.cached+len(article.Data) > cacheLimit {
		return
	}
	s.cache[messageID] = article
	s.cached += len(article.Data)
}

func (s *session) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *session) fetch(ctx context.Context, messageID string) (Article, nntp.Answer, error) {
	if article, found := s.lookup(messageID); found {
		return article, nntp.Found(), nil
	}
	release, err := s.acquire(ctx)
	if err != nil {
		return Article{}, nntp.Failed(), err
	}
	defer release()
	article, answer, err := s.articles.Fetch(ctx, messageID)
	if err == nil && answer.Kind() == nntp.AnswerFound {
		s.keep(messageID, article)
	}
	return article, answer, err
}

func (s *session) stat(ctx context.Context, messageID string) (nntp.Answer, error) {
	if _, found := s.lookup(messageID); found {
		return nntp.Found(), nil
	}
	release, err := s.acquire(ctx)
	if err != nil {
		return nntp.Failed(), err
	}
	defer release()
	return s.articles.Stat(ctx, messageID)
}
