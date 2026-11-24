package client

import (
	"net/http"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = ginkgo.Describe("attentiveBackoff", func() {
	var resp *http.Response

	ginkgo.BeforeEach(func() {
		resp = &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{},
		}
	})

	backoff := func(attemptNum int) time.Duration {
		return attentiveBackoff(time.Second, 30*time.Second, attemptNum, resp)
	}

	ginkgo.When("Retry-After is a number of seconds", func() {
		ginkgo.BeforeEach(func() {
			resp.Header.Set("Retry-After", "1")
		})

		ginkgo.It("waits that many seconds, whatever the attempt", func() {
			Expect(backoff(0)).To(Equal(time.Second))
			Expect(backoff(3)).To(Equal(time.Second))
		})
	})

	ginkgo.When("Retry-After is an HTTP date", func() {
		ginkgo.BeforeEach(func() {
			resp.Header.Set("Retry-After", time.Now().Add(3*time.Second).UTC().Format(http.TimeFormat))
		})

		ginkgo.It("waits until that time", func() {
			// HTTP dates have second precision, so the wait can be up to a second short.
			Expect(backoff(0)).To(BeNumerically("~", 2500*time.Millisecond, 600*time.Millisecond))
		})
	})

	ginkgo.When("Retry-After can't be parsed", func() {
		ginkgo.BeforeEach(func() {
			resp.Header.Set("Retry-After", "soon")
		})

		ginkgo.It("falls back to the rate limit backoff", func() {
			Expect(backoff(0)).To(BeNumerically("~", 5*time.Second, 1250*time.Millisecond))
		})
	})

	ginkgo.When("Retry-After is missing", func() {
		ginkgo.It("falls back to the rate limit backoff", func() {
			Expect(backoff(0)).To(BeNumerically("~", 5*time.Second, 1250*time.Millisecond))
			Expect(backoff(2)).To(BeNumerically("~", 20*time.Second, 5*time.Second))
		})

		ginkgo.It("caps the backoff at 10 minutes, plus jitter", func() {
			Expect(backoff(19)).To(BeNumerically("~", 10*time.Minute, 150*time.Second))
		})
	})

	ginkgo.When("the response is a server error", func() {
		ginkgo.BeforeEach(func() {
			resp.StatusCode = http.StatusInternalServerError
		})

		ginkgo.It("uses the default exponential backoff", func() {
			Expect(backoff(0)).To(Equal(time.Second))
			Expect(backoff(2)).To(Equal(4 * time.Second))
		})
	})
})
