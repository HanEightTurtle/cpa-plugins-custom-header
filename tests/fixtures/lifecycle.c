#define _GNU_SOURCE
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#ifndef EXECUTOR_INPUT_FORMAT
#define EXECUTOR_INPUT_FORMAT "openai-response"
#endif

// Minimal native CPA ABI fixture. It observes lifecycle events and provides
// one static Responses route that deliberately bypasses credential selection.
typedef struct {
    void *ptr;
    size_t len;
} buffer;

typedef struct {
    uint32_t abi_version;
    int (*call)(const char *, const uint8_t *, size_t, buffer *);
    void (*free_buffer)(void *, size_t);
    void (*shutdown)(void);
} plugin_api;

static const char registration[] =
    "{\"ok\":true,\"result\":{\"schema_version\":12,\"metadata\":{"
    "\"Name\":\"aaa-audit\",\"Version\":\"0.1\",\"Author\":\"audit\","
    "\"GitHubRepository\":\"https://github.com/router-for-me/CLIProxyAPI\"},"
    "\"capabilities\":{\"request_lifecycle_plugin\":true,\"request_interceptor\":true,"
    "\"request_interceptor_omit_body_before\":true,\"request_interceptor_omit_body_after\":true,"
    "\"executor\":true,\"executor_model_scope\":\"static\",\"model_router\":true,"
    "\"executor_input_formats\":[\"" EXECUTOR_INPUT_FORMAT "\"],\"executor_output_formats\":[\"openai-response\"]}}}";

// Base64-encoded SSE response.created and response.completed for resp-probe.
static const char stream[] =
    "{\"ok\":true,\"result\":{\"headers\":{\"Content-Type\":[\"text/event-stream\"]},\"chunks\":["
    "{\"Payload\":\"ZGF0YTogeyJ0eXBlIjoicmVzcG9uc2UuY3JlYXRlZCIsInJlc3BvbnNlIjp7ImlkIjoicmVzcC1wcm9iZSIsInN0YXR1cyI6ImluX3Byb2dyZXNzIiwib3V0cHV0IjpbXX19Cgo=\"},"
    "{\"Payload\":\"ZGF0YTogeyJ0eXBlIjoicmVzcG9uc2UuY29tcGxldGVkIiwicmVzcG9uc2UiOnsiaWQiOiJyZXNwLXByb2JlIiwic3RhdHVzIjoiY29tcGxldGVkIiwib3V0cHV0IjpbXX19Cgo=\"}]}}";

static pthread_mutex_t audit_lock = PTHREAD_MUTEX_INITIALIZER;

static void log_event(const char *method, const uint8_t *request, size_t size) {
    pthread_mutex_lock(&audit_lock);
    FILE *f = fopen("audit.rpc", "a");
    if (f != NULL) {
        fprintf(f, "%s %.*s\n", method, (int)size, (const char *)request);
        fclose(f);
    }
    pthread_mutex_unlock(&audit_lock);
}

static int plugin_call(const char *method, const uint8_t *request, size_t size, buffer *response) {
    if (method == NULL || response == NULL) {
        return 1;
    }
    const char *result = "{\"ok\":true,\"result\":{}}";
    if (strncmp(method, "request.", 8) == 0) {
        log_event(method, request, size);
    } else if (strcmp(method, "plugin.register") == 0 || strcmp(method, "plugin.reconfigure") == 0) {
        result = registration;
    } else if (strcmp(method, "executor.identifier") == 0) {
        result = "{\"ok\":true,\"result\":{\"identifier\":\"aaa-audit\"}}";
    } else if (strcmp(method, "executor.execute_stream") == 0) {
        result = stream;
    } else if (strcmp(method, "model.route") == 0 && request != NULL &&
               memmem(request, size, "\"audit-direct\"", sizeof("\"audit-direct\"") - 1) != NULL) {
        result = "{\"ok\":true,\"result\":{\"Handled\":true,\"TargetKind\":\"self\"}}";
    }
    size_t length = strlen(result);
    void *ptr = malloc(length);
    if (ptr == NULL) {
        return 1;
    }
    memcpy(ptr, result, length);
    response->ptr = ptr;
    response->len = length;
    return 0;
}

static void plugin_free(void *ptr, size_t len) {
    (void)len;
    free(ptr);
}

static void plugin_shutdown(void) {}

__attribute__((visibility("default")))
int cliproxy_plugin_init(const void *host, plugin_api *plugin) {
    if (host == NULL || plugin == NULL) {
        return 1;
    }
    *plugin = (plugin_api){1, plugin_call, plugin_free, plugin_shutdown};
    return 0;
}
