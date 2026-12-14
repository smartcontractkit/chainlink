// Package queuepb holds the consensus-queue reporting plugin's protobufs: its config, which travels in the OCR
// offchain config, and the parts of its KV state that are not shared with other packages.
package queuepb

//go:generate protoc --proto_path=../../../../../../ --go_out=../../../../../../ --go_opt=paths=source_relative core/services/ocr3_1/plugins/queue/queuepb/config.proto core/services/ocr3_1/plugins/queue/queuepb/state.proto
