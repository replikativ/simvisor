load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "guestrand",
    srcs = ["guestrand.go"],
    visibility = ["//:sandbox"],
    deps = [
        "//pkg/context",
        "//pkg/rand",
        "//pkg/sync",
    ],
)

go_test(
    name = "guestrand_test",
    size = "small",
    srcs = ["guestrand_test.go"],
    library = ":guestrand",
)
