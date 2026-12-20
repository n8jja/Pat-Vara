package vara

import (
	"strings"
	"sync"
)

type pubSub struct {
	in        chan publication
	req       chan subscriber
	done      chan struct{}
	closeOnce *sync.Once
}

type publication struct {
	value     string
	delivered chan struct{}
}

type subscriber struct {
	c        chan<- string
	quit     <-chan struct{}
	prefixes []string
}

func (s subscriber) wants(v string) bool {
	if s.prefixes == nil {
		return true
	}
	for _, prefix := range s.prefixes {
		if strings.HasPrefix(v, prefix) {
			return true
		}
	}
	return false
}

func (pb pubSub) Close() { pb.closeOnce.Do(func() { close(pb.done) }) }

func newPubSub() pubSub {
	pb := pubSub{
		in:        make(chan publication),
		req:       make(chan subscriber),
		done:      make(chan struct{}),
		closeOnce: new(sync.Once),
	}
	go func() {
		var subscribers []subscriber
		defer func() {
			// Signal all subscribers that the publisher is done.
			for _, r := range subscribers {
				close(r.c)
			}
		}()
		for {
			select {
			case <-pb.done:
				return
			case event, ok := <-pb.in:
				if !ok {
					return
				}
				for i := 0; i < len(subscribers); i++ {
					s := subscribers[i]
					if !s.wants(event.value) {
						continue
					}
					select {
					case <-pb.done:
						return
					case <-s.quit:
						subscribers = append(subscribers[:i], subscribers[i+1:]...)
						i--
					case s.c <- event.value:
					}
				}
				close(event.delivered)
			case req, ok := <-pb.req:
				if !ok {
					return
				}
				subscribers = append(subscribers, req)
			}
		}
	}()
	return pb
}

func (in pubSub) Publish(v string) {
	event := publication{value: v, delivered: make(chan struct{})}
	select {
	case in.in <- event:
	case <-in.done:
		return
	}
	select {
	case <-event.delivered:
	case <-in.done:
	}
}

func (in pubSub) Subscribe(prefix ...string) (<-chan string, func()) {
	c, cancel, _ := in.subscribeUntil(nil, prefix...)
	return c, cancel
}

func (in pubSub) subscribeUntil(stop <-chan struct{}, prefix ...string) (<-chan string, func(), bool) {
	c := make(chan string, 1)
	q := make(chan struct{}, 1)
	subscribed := false
	select {
	case in.req <- subscriber{c, q, prefix}:
		subscribed = true
	case <-in.done:
		close(c)
	case <-stop:
		close(c)
	}
	return c, func() {
		select {
		case q <- struct{}{}:
		default:
		}
	}, subscribed
}
