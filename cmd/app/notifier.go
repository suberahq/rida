package main

import (
	"context"
	"log/slog"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/services/notifications"
)

// notifier tells the system about a request waiting for approval while
// Rida's window is in the background. Where the system offers no
// notifications, as for an app that is not packaged, it tells nothing and
// Rida keeps its banner and badge.
type notifier struct {
	ns  *notifications.NotificationService
	log *slog.Logger
	// open shows the request a notification was clicked for.
	open func(requestID string)

	mu      sync.Mutex
	ready   bool
	allowed bool
	asked   bool
}

func newNotifier(log *slog.Logger) *notifier {
	return &notifier{ns: notifications.New(), log: log}
}

// ServiceStartup starts the system's notifications; a failure turns them
// off rather than stopping Rida.
func (n *notifier) ServiceStartup(ctx context.Context, options application.ServiceOptions) error {
	if err := n.ns.ServiceStartup(ctx, options); err != nil {
		n.log.Info("system notifications are off", "err", err)
		return nil
	}
	n.ns.OnNotificationResponse(func(r notifications.NotificationResult) {
		if r.Error != nil || n.open == nil {
			return
		}
		if id, ok := r.Response.UserInfo["request"].(string); ok && id != "" {
			n.open(id)
		}
	})
	n.mu.Lock()
	n.ready = true
	n.mu.Unlock()
	return nil
}

func (n *notifier) ServiceShutdown() error {
	n.mu.Lock()
	ready := n.ready
	n.mu.Unlock()
	if !ready {
		return nil
	}
	return n.ns.ServiceShutdown()
}

// send shows a notification for a request, asking the system's permission
// the first time. It does not wait for the system.
func (n *notifier) send(requestID, title, body string, sound bool) {
	go func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if !n.ready {
			return
		}
		if !n.asked {
			n.asked = true
			ok, err := n.ns.CheckNotificationAuthorization()
			if err == nil && !ok {
				ok, err = n.ns.RequestNotificationAuthorization()
			}
			if err != nil {
				n.log.Info("system notifications are off", "err", err)
			}
			n.allowed = ok
		}
		if !n.allowed {
			return
		}
		opts := notifications.NotificationOptions{
			ID: "rida-request-" + requestID, Title: title, Body: body, ThreadID: "rida-approvals",
			Data: map[string]any{"request": requestID},
		}
		if !sound {
			opts.Sound = &notifications.NotificationSound{Silent: true}
		}
		if err := n.ns.SendNotification(opts); err != nil {
			n.log.Info("send a notification", "err", err)
		}
	}()
}
