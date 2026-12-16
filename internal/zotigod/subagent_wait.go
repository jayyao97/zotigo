package zotigod

import "time"

// A wait may span a parent turn change. Keep its claim until the worker
// accepts the response, or release it when the worker or turn goes away.
type childWaitKey struct {
	childOwner
	request string
}

type childWait struct {
	cancelled            chan struct{}
	expiry               *time.Timer
	deliveries, returned []*childDelivery
}

func (m *childManager) finishWait(key childWaitKey, accepted bool) {
	if g := m.group(key.session, false); g != nil {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.releaseWait(key, accepted)
	}
}

// Caller holds g.mu.
func (g *childGroup) releaseWait(key childWaitKey, accepted bool) {
	pending := g.waits[key]
	if pending == nil {
		return
	}
	delete(g.waits, key)
	pending.expiry.Stop()
	close(pending.cancelled)
	g.releaseDeliveries(pending, accepted)
}

func (g *childGroup) releaseDeliveries(pending *childWait, accepted bool) {
	if accepted {
		for _, delivery := range pending.returned {
			delivery.notify = nil
		}
	}
	for _, delivery := range pending.deliveries {
		delivery.waiters--
		delivery.tryNotify(g.ctx)
	}
}
