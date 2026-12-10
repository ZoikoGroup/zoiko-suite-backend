package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/accounts-receivable-svc/internal/ar08"
	"zoiko.io/accounts-receivable-svc/internal/kit"
)

// startInboundSettlement runs the D5 consumer of Banking's InboundSettlementConfirmed / Reversed events (CTO directive
// ZS-BNK05-CTO-001). It is OFF unless AR_INBOUND_SETTLEMENT_ENABLED=true, like the Banking producer side. It creates or links
// AR-08 receipts and never posts to the GL. The returned func closes the reader.
func startInboundSettlement(ctx context.Context, deps kit.Deps, brokers []string, defaultGroup string, log *zap.Logger) func() {
	if os.Getenv("AR_INBOUND_SETTLEMENT_ENABLED") != "true" {
		return func() {}
	}
	topics := strings.Split(envOr("AR_INBOUND_SETTLEMENT_TOPICS", "zoiko.banking.connector.events"), ",")
	reader := kafka.NewReader(kafka.ReaderConfig{
		Brokers:     brokers,
		GroupID:     envOr("AR_INBOUND_SETTLEMENT_GROUP_ID", defaultGroup+".inbound-settlement"),
		GroupTopics: topics,
		StartOffset: kafka.FirstOffset,
		// A nil ErrorLogger hides a consumer that cannot join its group behind one that looks idle.
		ErrorLogger: kafka.LoggerFunc(func(msg string, args ...interface{}) {
			log.Warn(fmt.Sprintf("inbound-settlement reader: "+msg, args...))
		}),
	})
	go ar08.NewInbound(deps).Run(ctx, reader, func(outcome string) {
		log.Info("inbound settlement processed", zap.String("outcome", outcome))
	})
	log.Info("inbound settlement consumer on", zap.Strings("topics", topics))
	return func() { _ = reader.Close() }
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
