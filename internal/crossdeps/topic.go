package crossdeps

import (
	"regexp"
	"strings"
)

var (
	routingKeyRe = regexp.MustCompile(`(?i)routing[ _-]?key[\s:=]+["'\x60]?([A-Za-z0-9_.:*#/-]+)`)
	parenRe      = regexp.MustCompile(`\s*\([^)]*\)`)
	topicPrefix  = regexp.MustCompile(`(?i)^(topic|queue|stream|subject|channel|exchange)[\s:]+`)
)

// TopicKey turns the topic name a model wrote into the name both sides of a
// queue share. Models describe one RabbitMQ queue as "exchange robot-shop,
// routing key orders" in the publisher's doc and "orders (exchange robot-shop,
// routing key orders)" in the consumer's, so without this the publisher and
// the consumer land on two different topic nodes.
func TopicKey(name string) string {
	s := strings.TrimSpace(name)
	if m := routingKeyRe.FindStringSubmatch(s); m != nil {
		return strings.Trim(m[1], ".,;")
	}
	s = strings.TrimSpace(parenRe.ReplaceAllString(s, ""))
	s = topicPrefix.ReplaceAllString(s, "")
	s = strings.Trim(s, "`\"' ")
	if s == "" {
		return strings.TrimSpace(name)
	}
	return s
}
