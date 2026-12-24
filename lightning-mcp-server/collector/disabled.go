package collector

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
)

const (
	// lnd re-enables a channel by itself once the peer has stayed connected
	// for 19 minutes; only a longer time is worth a message.
	disabledAlertAfter = 30 * time.Minute
	// After a longer gap between two checks (we or lnd were down) the clock
	// starts again.
	disabledMaxGap = 25 * time.Minute
)

// Disabled reports channels that are connected but disabled, and tells when
// they are enabled again. While disabled, no payment is routed through them,
// and nothing else shows it: the health label is computed once a day.
func (c *Collector) Disabled(ctx context.Context) error {
	if c.planned() {
		return nil
	}
	if c.ourPubkey == "" {
		gi, err := c.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
		if err != nil {
			return err
		}
		c.ourPubkey = gi.IdentityPubkey
	}
	lc, err := c.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{PeerAliasLookup: true})
	if err != nil {
		return err
	}
	for _, ch := range lc.Channels {
		e, err := c.LN.GetChanInfo(ctx, &lnrpc.ChanInfoRequest{ChanId: ch.ChanId})
		if err != nil {
			c.logf("getchaninfo %d: %v", ch.ChanId, err)
			continue
		}
		local, remote := e.Node1Policy, e.Node2Policy
		if e.Node2Pub == c.ourPubkey {
			local, remote = remote, local
		}
		c.checkDisabled(ch, "local", local)
		c.checkDisabled(ch, "remote", remote)
	}
	return nil
}

func (c *Collector) checkDisabled(ch *lnrpc.Channel, side string, p *lnrpc.RoutingPolicy) {
	if p == nil {
		return
	}
	// The mark is "<first seen> <last seen> <0|1 reported>".
	id, now := cid(ch.ChanId), c.now().Unix()
	key := "disabled:" + id + ":" + side
	var since, last int64
	var reported int
	_, err := fmt.Sscanf(c.Store.GetMeta(key), "%d %d %d", &since, &last, &reported)
	marked := err == nil

	name := strings.Join(strings.Fields(ch.PeerAlias), " ")
	if name == "" {
		name = id
	}
	who := map[string]string{"local": "こちら側", "remote": "相手側"}[side]
	set := func(v string) {
		if err := c.Store.SetMeta(key, v); err != nil {
			c.logf("disabled mark: %v", err)
		}
	}
	switch {
	case !p.Disabled:
		if !marked {
			return
		}
		if reported == 1 {
			c.alert(fmt.Sprintf("enabled:%s:%s:%d", id, side, since), "channel_enabled", id,
				fmt.Sprintf("「%s」の%sが有効に戻りました（無効だったのは約 %d 分）。", name, who, (now-since)/60), nil)
		}
		set("")
	case !ch.Active:
		// Disabled because the peer is offline: expected, and lnd needs its
		// 19 minutes after the reconnect.
		if marked && reported == 0 {
			set("")
		}
	default:
		if !marked || (reported == 0 && now-last > int64(disabledMaxGap/time.Second)) {
			since, reported = now, 0
		}
		if reported == 0 && now-since >= int64(disabledAlertAfter/time.Second) {
			msg := fmt.Sprintf("「%s」は接続中なのに、%sが無効のままです（%d 分以上）。", name, who, (now-since)/60)
			if side == "local" {
				msg += "こちらから送り出す経路に使われません。手で戻すには:\nlncli updatechanstatus --action enable --chan_point " + ch.ChannelPoint
			} else {
				msg += "相手から入ってくる経路に使われません。直せるのは相手だけです。"
			}
			c.alert(fmt.Sprintf("disabled:%s:%s:%d", id, side, since), "channel_disabled", id, msg, nil)
			reported = 1
		}
		set(fmt.Sprintf("%d %d %d", since, now, reported))
	}
}
