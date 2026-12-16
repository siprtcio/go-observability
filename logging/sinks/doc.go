// Package sinks holds optional extra destinations for logging.Config.Sinks.
// Logs normally reach the backend from stdout/stderr through the collector;
// these exist for services that still ship to syslog or Sentry.
package sinks
