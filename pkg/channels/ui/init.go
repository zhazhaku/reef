package ui

import (
	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/channels"
	"github.com/zhazhaku/reef/pkg/config"
)

func init() {
	channels.RegisterSafeFactory(config.ChannelUI,
		func(bc *config.Channel, settings *config.UISettings, b *bus.MessageBus) (channels.Channel, error) {
			return NewUIChannel(bc, settings, b)
		})
}
