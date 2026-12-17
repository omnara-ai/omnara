#include <ngx_config.h>
#include <ngx_core.h>
#include <ngx_http.h>

static u_char *
before(u_char *start, u_char *end, const char *marker)
{
    u_char *match = memmem(start, end - start, marker, strlen(marker));
    return match ? match : end;
}

static void
redact(ngx_log_t *log, ngx_uint_t level, u_char *buf, size_t len)
{
    u_char *end = buf + len;
    u_char *ref = before(buf, end, ", referrer: ");
    u_char *req = before(buf, ref, ", request: \"");
    u_char *cut = before(buf, ref, "?");

    if (req < cut) {
        cut = before(req, cut, "#");
    }
    if (cut < end) {
        if (req < cut && cut < ref && end - cut >= 2) {
            *cut++ = '"';
        }
        *cut++ = LF;
    }
    (void) ngx_write_fd(ngx_stderr, buf, cut - buf);
}

static char *
configure(ngx_conf_t *cf, ngx_command_t *cmd, void *conf)
{
    ngx_http_core_loc_conf_t *loc;

    loc = ngx_http_conf_get_module_loc_conf(cf, ngx_http_core_module);
    if (loc->error_log != NULL) {
        return "is duplicate";
    }

    loc->error_log = ngx_pcalloc(cf->pool, sizeof(ngx_log_t));
    if (loc->error_log == NULL) {
        return NGX_CONF_ERROR;
    }
    loc->error_log->log_level = NGX_LOG_NOTICE;
    loc->error_log->writer = redact;
    return NGX_CONF_OK;
}

static ngx_command_t commands[] = {
    { ngx_string("redacted_error_log"), NGX_HTTP_MAIN_CONF | NGX_CONF_NOARGS,
      configure, 0, 0, NULL },
    ngx_null_command
};

static ngx_http_module_t context;

ngx_module_t ngx_http_redact_module = {
    NGX_MODULE_V1, &context, commands, NGX_HTTP_MODULE,
    NULL, NULL, NULL, NULL, NULL, NULL, NULL,
    NGX_MODULE_V1_PADDING
};
