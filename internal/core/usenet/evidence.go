package usenet

import (
	"sync"

	"github.com/sirrobot01/decypharr/internal/core/usenet/gate"
	"github.com/sirrobot01/decypharr/internal/nntp"
)

type evidence struct {
	mu          sync.Mutex
	unchecked   string
	missing     string
	wireMiss    nntp.Answer
	corrupt     string
	misplacedIn string
	panickedIn  string
}

func keepFirst(current *string, what string) {
	if *current == "" || what < *current {
		*current = what
	}
}

func (e *evidence) answered(answer nntp.Answer, err error, what string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch answer.Kind() {
	case nntp.AnswerFound:
		if err == nil {
			return true
		}
		keepFirst(&e.unchecked, what)
	case nntp.AnswerMissing:
		keepFirst(&e.missing, what)
		e.wireMiss = answer
	case nntp.AnswerCorrupt:
		keepFirst(&e.corrupt, what)
	case nntp.AnswerNone, nntp.AnswerFailed, nntp.AnswerNotFound:
		keepFirst(&e.unchecked, what)
	}
	return false
}

func (e *evidence) misplaced(what string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	keepFirst(&e.misplacedIn, what)
}

func (e *evidence) failure() (gate.Result, nntp.Answer, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.panickedIn != "":
		return gate.Rejected("the parser panicked on " + e.panickedIn), nntp.Answer{}, true
	case e.unchecked != "":
		return gate.Incomplete("no definite answer for " + e.unchecked), nntp.Failed(), true
	case e.missing != "":
		return gate.ArticlesMissing(e.wireMiss, e.missing), e.wireMiss, true
	case e.corrupt != "":
		return gate.Rejected("corrupt article in " + e.corrupt), nntp.Answer{}, true
	case e.misplacedIn != "":
		return gate.Rejected("the articles do not fit the NZB layout of " + e.misplacedIn), nntp.Answer{}, true
	}
	return gate.Result{}, nntp.Answer{}, false
}

func (e *evidence) panicked(what string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	keepFirst(&e.panickedIn, what)
}
