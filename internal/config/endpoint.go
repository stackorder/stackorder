package config

import (
	"net"
	"net/url"
	"regexp"
	"strings"
)

// Match S3 hostnames, not unrelated AWS services such as load balancers.
// Capture the region to distinguish partitions with separate bucket namespaces.
var awsS3Host = regexp.MustCompile(`^(?:[a-z0-9-]+\.)*s3(?:-accesspoint)?(?:-fips)?(?:\.dualstack)?[.-]([a-z]{2}(?:-[a-z]+)+-[0-9]+)\.(?:vpce\.)?(?:amazonaws\.com(?:\.cn)?|api\.aws)$`)

// AWSService identifies the S3 partition selected by an SDK region.
func AWSService(region string) string {
	switch {
	case strings.HasPrefix(region, "cn-"):
		return "aws-cn"
	case strings.HasPrefix(region, "us-gov-"):
		return "aws-us-gov"
	default:
		return "aws"
	}
}

// S3Endpoint returns the canonical spelling of the S3 endpoint URL that an
// S3 backend configures in endpoints.s3 or the deprecated endpoint, such as
// https://<account>.r2.cloudflarestorage.com for Cloudflare R2: white space
// trimmed, https:// added when there is no scheme, scheme and host in
// lower case, the scheme's default port and any trailing slash dropped, and
// no query, fragment or user information. An empty or blank endpoint
// yields "", and one that is not a URL is returned trimmed of white space
// and trailing slashes.
func S3Endpoint(endpoint string) string {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return ""
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return strings.TrimRight(endpoint, "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	if h, port, err := net.SplitHostPort(host); err == nil &&
		(scheme == "https" && port == "443" || scheme == "http" && port == "80") {
		host = h
		if strings.Contains(h, ":") {
			host = "[" + h + "]"
		}
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/")
}

// S3Service returns an AWS partition for recognized S3 endpoints, the
// canonical URL for other services, or "" for an unspecified endpoint.
func S3Service(endpoint string) string {
	endpoint = S3Endpoint(endpoint)
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Port() != "" || u.Path != "" {
		return endpoint
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	if host == "s3.amazonaws.com" {
		return "aws"
	}
	if match := awsS3Host.FindStringSubmatch(host); match != nil {
		return AWSService(match[1])
	}
	return endpoint
}
