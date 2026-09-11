package main

import (
	"fmt"
	"time"

	"ratelimiter/tokenbucket"
)

func main() {
	// capacity=5, refill=0.5 tokens/sec (=> 5 tokens every 10s).
	b := tokenbucket.NewBucket(5, 0.5)

	fmt.Println("-- burst of 7 requests immediately --")
	for i := 1; i <= 7; i++ {
		allowed := b.Allow()
		fmt.Printf("req %d: allowed=%v remaining=%.2f\n", i, allowed, b.Remaining())
	}

	fmt.Println("\n-- waiting 4 seconds (expect ~2 tokens back) --")
	time.Sleep(4 * time.Second)
	fmt.Printf("remaining after wait: %.2f\n", b.Remaining())

	fmt.Println("\n-- trying 3 more requests --")
	for i := 1; i <= 3; i++ {
		allowed := b.Allow()
		fmt.Printf("req %d: allowed=%v remaining=%.2f\n", i, allowed, b.Remaining())
	}

	fmt.Println("\n-- multi-client isolation check via Manager --")
	mgr := tokenbucket.NewManager(2, 1)
	fmt.Println("client A:", mgr.Allow("client-a"), mgr.Allow("client-a"), mgr.Allow("client-a"))
	fmt.Println("client B:", mgr.Allow("client-b"), mgr.Allow("client-b"), mgr.Allow("client-b"))
}