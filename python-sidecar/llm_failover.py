"""Bounded provider/model failover shared by every sidecar LLM call."""
from __future__ import annotations

import asyncio
import copy
import hashlib
import json
import logging
import threading
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from dataclasses import dataclass
from typing import Any, Awaitable, Callable, TypeVar

import httpx

from llm_http_pool import acquire_sync_client, close_owned_sync_client

from llm_endpoint import resolve_llm_model_list_endpoint
from llm_model_identity import ModelIdentityError
from llm_provider_error import (
    LLMFailoverExhaustedError,
    LLMProviderError,
    is_llm_candidate_permanent_error,
    is_llm_failover_error,
    llm_provider_error_from_exception,
    sanitize_llm_provider_error_text,
)


logger = logging.getLogger("python-agent")

_MAX_RETRIES = 2
_DISCOVERY_TIMEOUT_SECONDS = 15.0
_DISCOVERY_SUCCESS_TTL_SECONDS = 30 * 60
_DISCOVERY_FAILURE_TTL_SECONDS = 2 * 60
_MAX_DISCOVERY_BYTES = 1 << 20
_DISCOVERY_CACHE_LIMIT = 256
_DEFAULT_CANDIDATE_COOLDOWN_SECONDS = 15 * 60
_DEFAULT_PROFILE_COOLDOWN_SECONDS = 5 * 60
_TRANSIENT_FAILURE_THRESHOLD = 2
_HEALTH_REGISTRY_LIMIT = 4_096
_HEALTH_RETENTION_SECONDS = 24 * 60 * 60
_CATALOG_AUTHENTICATED_KEY = "_failover_catalog_authenticated"

# These values describe the live request, not a persisted provider profile.
# Every fallback profile must remain inside the same project/session and use the
# same project settings snapshot after provider rotation.
_REQUEST_SCOPE_CONFIG_KEYS = (
    "session_id",
    "project_id",
    "generation_task_policies",
    "generation_settings_revision",
    "structured_timeout_seconds",
)

T = TypeVar("T")


@dataclass(frozen=True)
class FailoverPolicy:
    enabled: bool = True
    retry_count: int = _MAX_RETRIES
    base_delay_seconds: float = 1.0
    max_delay_seconds: float = 30.0
    auto_discover_models: bool = True
    max_models_per_profile: int = 3
    candidate_cooldown_seconds: float = _DEFAULT_CANDIDATE_COOLDOWN_SECONDS
    profile_cooldown_seconds: float = _DEFAULT_PROFILE_COOLDOWN_SECONDS
    ranking_metric: str = "novel_story"
    ranked_model_aliases: tuple[str, ...] = ()


@dataclass
class _DiscoveryEntry:
    models: list[str]
    error: str
    expires_at: float


@dataclass
class _HealthEntry:
    consecutive_failures: int = 0
    blocked_until: float = 0.0
    half_open_in_flight: bool = False
    last_touched: float = 0.0


_discovery_lock = threading.RLock()
_discovery_cache: dict[str, _DiscoveryEntry] = {}
_discovery_flights: dict[str, threading.Event] = {}
_health_lock = threading.RLock()
_provider_health: dict[str, _HealthEntry] = {}


def _prune_discovery_cache_locked(now: float, preserve_key: str = "") -> None:
    for key, entry in list(_discovery_cache.items()):
        if key != preserve_key and entry.expires_at <= now:
            _discovery_cache.pop(key, None)
    while len(_discovery_cache) > _DISCOVERY_CACHE_LIMIT:
        candidates = (
            (key, entry.expires_at)
            for key, entry in _discovery_cache.items()
            if key != preserve_key
        )
        oldest = min(candidates, key=lambda item: item[1], default=None)
        if oldest is None:
            break
        _discovery_cache.pop(oldest[0], None)


def _bounded_int(value: Any, fallback: int, minimum: int, maximum: int) -> int:
    try:
        resolved = int(value)
    except (TypeError, ValueError):
        return fallback
    return max(minimum, min(resolved, maximum))


def failover_policy_from_config(cfg: dict[str, Any] | None) -> FailoverPolicy:
    raw = (cfg or {}).get("failover_policy")
    if not isinstance(raw, dict):
        return FailoverPolicy()
    base_delay_ms = _bounded_int(raw.get("base_delay_ms"), 1000, 100, 60_000)
    max_delay_ms = _bounded_int(raw.get("max_delay_ms"), 30_000, base_delay_ms, 120_000)
    aliases = tuple(_string_list(raw.get("ranked_model_aliases")))
    metric = str(raw.get("ranking_metric") or "novel_story").strip().lower()
    if metric not in {"novel_story", "overall"}:
        metric = "novel_story"
    return FailoverPolicy(
        enabled=bool(raw.get("enabled", True)),
        retry_count=_bounded_int(raw.get("retry_count"), _MAX_RETRIES, 0, _MAX_RETRIES),
        base_delay_seconds=base_delay_ms / 1000.0,
        max_delay_seconds=max_delay_ms / 1000.0,
        auto_discover_models=bool(raw.get("auto_discover_models", True)),
        max_models_per_profile=_bounded_int(raw.get("max_models_per_profile"), 3, 1, 10),
        candidate_cooldown_seconds=float(_bounded_int(
            raw.get("candidate_cooldown_seconds"),
            _DEFAULT_CANDIDATE_COOLDOWN_SECONDS,
            5,
            86_400,
        )),
        profile_cooldown_seconds=float(_bounded_int(
            raw.get("profile_cooldown_seconds"),
            _DEFAULT_PROFILE_COOLDOWN_SECONDS,
            5,
            86_400,
        )),
        ranking_metric=metric,
        ranked_model_aliases=aliases,
    )


def _string_list(value: Any) -> list[str]:
    if not isinstance(value, (list, tuple)):
        return []
    result: list[str] = []
    seen: set[str] = set()
    for item in value:
        if not isinstance(item, str):
            continue
        text = item.strip()
        key = text.lower()
        if not text or key in seen:
            continue
        seen.add(key)
        result.append(text)
    return result


def _normalize_model_id(value: str) -> str:
    return "".join(character for character in value.lower().strip() if character.isalnum())


def _ranking_index(model: str, aliases: tuple[str, ...]) -> int:
    normalized = _normalize_model_id(model)
    for index, alias in enumerate(aliases):
        if normalized == alias or (len(alias) >= 8 and alias in normalized):
            return index
    return len(aliases) + 1


def _sort_model_names(values: list[str], aliases: tuple[str, ...]) -> list[str]:
    unique = _string_list(values)
    return sorted(unique, key=lambda item: (_ranking_index(item, aliases), item.lower()))


def _profile_configs(cfg: dict[str, Any]) -> list[dict[str, Any]]:
    result = [copy.deepcopy(cfg)]
    fallbacks = cfg.get("fallback_configs")
    if isinstance(fallbacks, list):
        for item in fallbacks:
            if not isinstance(item, dict):
                continue
            candidate = copy.deepcopy(item)
            for key in _REQUEST_SCOPE_CONFIG_KEYS:
                if key in cfg:
                    candidate[key] = copy.deepcopy(cfg[key])
            result.append(candidate)
    return result


def _quality_route_profiles(
    cfg: dict[str, Any], profiles: list[dict[str, Any]],
) -> list[dict[str, Any]]:
    """Keep sidecar candidates inside the Go-selected quality sequence.

    Most chapter calls are routed before reaching the sidecar. This second
    boundary is deliberate: a direct sidecar task must not silently cross from
    the creative sequence into the advanced sequence (or vice versa) merely
    because a stale fallback config is still attached to the request.
    """
    sequence = str(cfg.get("quality_route_sequence") or "").strip().lower()
    if sequence not in {"creative", "advanced"}:
        return profiles
    policy = cfg.get("failover_policy")
    if not isinstance(policy, dict):
        return []
    key = "creative_profile_order" if sequence == "creative" else "advanced_profile_order"
    ordered_ids = _string_list(policy.get(key))
    if not ordered_ids:
        return []
    by_id = {
        str(profile.get("profile_id") or "").strip(): profile
        for profile in profiles
        if str(profile.get("profile_id") or "").strip()
    }
    return [by_id[profile_id] for profile_id in ordered_ids if profile_id in by_id]


def _model_discovery_endpoint(cfg: dict[str, Any]) -> tuple[str, str]:
    endpoint, api_style = resolve_llm_model_list_endpoint(cfg)
    style = str(api_style or "").strip()
    if style.endswith("/messages") or style == "gemini":
        raise ValueError(f"model discovery is unsupported for {style or 'unknown'} protocol")
    return endpoint, style


def _discovery_key(cfg: dict[str, Any]) -> str:
    endpoint, style = _model_discovery_endpoint(cfg)
    credential = hashlib.sha256(str(cfg.get("api_key") or "").encode("utf-8")).hexdigest()
    return hashlib.sha256(f"{endpoint.lower()}\0{style.lower()}\0{credential}".encode("utf-8")).hexdigest()


def _likely_generative_model(model_id: str) -> bool:
    normalized = model_id.lower().strip()
    if not normalized or any(marker in normalized for marker in (
        "embedding", "embed-", "text-embedding", "rerank", "moderation",
        "whisper", "speech", "tts", "dall-e", "image", "bge-", "clip-",
    )):
        return False
    return not (
        normalized == "asr"
        or normalized.startswith("asr-")
        or normalized.endswith("-asr")
        or "/asr-" in normalized
    )


def _parse_discovered_models(raw: bytes) -> list[str]:
    payload = json.loads(raw)
    if not isinstance(payload, dict):
        return []
    items = payload.get("data")
    if not isinstance(items, list):
        items = payload.get("models")
    if not isinstance(items, list):
        return []
    result: list[str] = []
    for item in items:
        model_id = ""
        if isinstance(item, str):
            model_id = item
        elif isinstance(item, dict):
            model_id = next((
                str(item.get(key) or "").strip()
                for key in ("id", "model", "name")
                if str(item.get(key) or "").strip()
            ), "")
        if model_id and _likely_generative_model(model_id):
            result.append(model_id)
    return _string_list(result)


def _fetch_discovered_models(cfg: dict[str, Any]) -> list[str]:
    endpoint, _ = _model_discovery_endpoint(cfg)
    headers = {"Accept": "application/json"}
    api_key = str(cfg.get("api_key") or "").strip()
    if api_key:
        headers["Authorization"] = f"Bearer {api_key}"
    raw = bytearray()
    timeout = httpx.Timeout(_DISCOVERY_TIMEOUT_SECONDS)
    client, owned_client = acquire_sync_client(httpx.Client, timeout)
    try:
        with client.stream("GET", endpoint, headers=headers, timeout=timeout) as response:
            if response.status_code >= 400:
                raise RuntimeError(f"model discovery returned HTTP {response.status_code}")
            content_length = response.headers.get("content-length")
            if content_length:
                try:
                    if int(content_length) > _MAX_DISCOVERY_BYTES:
                        raise RuntimeError(
                            f"model discovery response exceeds {_MAX_DISCOVERY_BYTES} bytes"
                        )
                except ValueError:
                    pass
            for chunk in response.iter_bytes():
                raw.extend(chunk)
                if len(raw) > _MAX_DISCOVERY_BYTES:
                    raise RuntimeError(
                        f"model discovery response exceeds {_MAX_DISCOVERY_BYTES} bytes"
                    )
    finally:
        if owned_client:
            close_owned_sync_client(client)
    models = _parse_discovered_models(bytes(raw))
    if not models:
        raise RuntimeError("model discovery response contained no generative model IDs")
    return models


def discover_models(cfg: dict[str, Any]) -> list[str]:
    key = _discovery_key(cfg)
    while True:
        with _discovery_lock:
            now = time.monotonic()
            _prune_discovery_cache_locked(now)
            cached = _discovery_cache.get(key)
            if cached and cached.expires_at > now:
                if cached.error:
                    raise RuntimeError(cached.error)
                return list(cached.models)
            flight = _discovery_flights.get(key)
            if flight is None:
                flight = threading.Event()
                _discovery_flights[key] = flight
                break
        flight.wait(timeout=_DISCOVERY_TIMEOUT_SECONDS + 1)

    try:
        models = _fetch_discovered_models(cfg)
        error = ""
        ttl = _DISCOVERY_SUCCESS_TTL_SECONDS
    except Exception as exc:
        models = []
        error = sanitize_llm_provider_error_text(exc, cfg.get("api_key")) or "model discovery failed"
        ttl = _DISCOVERY_FAILURE_TTL_SECONDS
    with _discovery_lock:
        _discovery_cache[key] = _DiscoveryEntry(models, error, time.monotonic() + ttl)
        _prune_discovery_cache_locked(time.monotonic(), key)
        _discovery_flights.pop(key, None)
        flight.set()
    if error:
        raise RuntimeError(error)
    return list(models)


def build_failover_candidates(cfg: dict[str, Any]) -> tuple[list[dict[str, Any]], FailoverPolicy]:
    policy = failover_policy_from_config(cfg)
    if not policy.enabled:
        return [copy.deepcopy(cfg)], policy

    profiles = _quality_route_profiles(cfg, _profile_configs(cfg))
    if not profiles:
        return [], policy
    discoveries: dict[int, list[str]] = {}
    discoverable: list[int] = []
    for index, profile in enumerate(profiles):
        configured = _string_list([profile.get("model"), *_string_list(profile.get("fallback_models"))])
        if (
            policy.auto_discover_models
            and bool(profile.get("auto_discover_models", False))
            and len(configured) < policy.max_models_per_profile
        ):
            discoverable.append(index)

    if discoverable:
        with ThreadPoolExecutor(max_workers=min(4, len(discoverable))) as executor:
            futures = {executor.submit(discover_models, profiles[index]): index for index in discoverable}
            for future in as_completed(futures):
                index = futures[future]
                try:
                    discoveries[index] = future.result()
                except Exception as exc:
                    logger.debug(
                        "LLM model auto-discovery unavailable for profile=%s model=%s: %s",
                        str(profiles[index].get("profile_name") or ""),
                        str(profiles[index].get("model") or ""),
                        sanitize_llm_provider_error_text(exc, profiles[index].get("api_key")),
                    )

    per_profile: list[list[dict[str, Any]]] = []
    for index, profile in enumerate(profiles):
        primary = str(profile.get("model") or "").strip()
        if not primary or not str(profile.get("base_url") or "").strip():
            continue
        configured_fallbacks = _string_list(profile.get("fallback_models"))
        discovered_fallbacks = _sort_model_names(
            discoveries.get(index, []), policy.ranked_model_aliases,
        )
        # Explicit fallback order is a user override. Discovery only fills the
        # remaining candidate slots after those configured choices.
        model_names = _string_list([
            primary, *configured_fallbacks, *discovered_fallbacks,
        ])[: policy.max_models_per_profile]
        candidates: list[dict[str, Any]] = []
        for model_name in model_names:
            candidate = copy.deepcopy(profile)
            candidate["model"] = model_name
            candidate["failover_managed"] = True
            candidate[_CATALOG_AUTHENTICATED_KEY] = index in discoveries
            candidate.pop("fallback_configs", None)
            candidate.pop("failover_policy", None)
            candidates.append(candidate)
        per_profile.append(candidates)

    result: list[dict[str, Any]] = []
    seen: set[str] = set()
    round_index = 0
    while any(round_index < len(candidates) for candidates in per_profile):
        for candidates in per_profile:
            if round_index >= len(candidates):
                continue
            candidate = candidates[round_index]
            credential = hashlib.sha256(str(candidate.get("api_key") or "").encode("utf-8")).hexdigest()
            key = "\0".join((
                str(candidate.get("base_url") or "").strip().lower(),
                str(candidate.get("model") or "").strip().lower(), credential,
            ))
            if key not in seen:
                seen.add(key)
                result.append(candidate)
        round_index += 1
    return result or [copy.deepcopy(cfg)], policy


def failover_backoff(policy: FailoverPolicy, retry_number: int) -> float:
    if retry_number <= 0:
        return 0.0
    return min(policy.max_delay_seconds, policy.base_delay_seconds * (2 ** (retry_number - 1)))


def _provider_profile_identity(cfg: dict[str, Any]) -> str:
    credential = hashlib.sha256(str(cfg.get("api_key") or "").strip().encode("utf-8")).hexdigest()
    identity = "\0".join((
        str(cfg.get("provider") or "").strip().lower(),
        str(cfg.get("base_url") or "").strip().rstrip("/").lower(),
        str(cfg.get("api_style") or "").strip().lower(),
        credential,
    ))
    profile_id = str(cfg.get("profile_id") or "").strip()
    return f"profile:{profile_id}\0{identity}" if profile_id else identity


def _provider_candidate_identity(cfg: dict[str, Any]) -> str:
    return f"{_provider_profile_identity(cfg)}\0model:{str(cfg.get('model') or '').strip().lower()}"


def _health_profile_key(cfg: dict[str, Any]) -> str:
    return f"profile\0{_provider_profile_identity(cfg)}"


def _health_candidate_key(cfg: dict[str, Any]) -> str:
    return f"candidate\0{_provider_candidate_identity(cfg)}"


def _try_acquire_provider_health(cfg: dict[str, Any], now: float | None = None) -> tuple[bool, float]:
    if not cfg.get("failover_managed"):
        return True, 0.0
    current = time.monotonic() if now is None else now
    keys = (_health_profile_key(cfg), _health_candidate_key(cfg))
    retry_delay = 0.0
    with _health_lock:
        for key in keys:
            entry = _provider_health.get(key)
            if entry is None:
                continue
            if entry.half_open_in_flight:
                retry_delay = max(retry_delay, 1.0)
            elif current < entry.blocked_until:
                wait = entry.blocked_until - current
                retry_delay = max(retry_delay, wait)
        if retry_delay > 0:
            return False, retry_delay
        for key in keys:
            entry = _provider_health.get(key)
            if entry is None or entry.blocked_until <= 0:
                continue
            entry.half_open_in_flight = True
            entry.last_touched = current
    return True, 0.0


def _release_provider_health_probe(cfg: dict[str, Any], now: float | None = None) -> None:
    if not cfg.get("failover_managed"):
        return
    current = time.monotonic() if now is None else now
    with _health_lock:
        for key in (_health_profile_key(cfg), _health_candidate_key(cfg)):
            entry = _provider_health.get(key)
            if entry is not None:
                entry.half_open_in_flight = False
                entry.last_touched = current


def _record_provider_health_success(cfg: dict[str, Any]) -> None:
    if not cfg.get("failover_managed"):
        return
    with _health_lock:
        _provider_health.pop(_health_profile_key(cfg), None)
        _provider_health.pop(_health_candidate_key(cfg), None)


def _prune_provider_health_locked(now: float) -> None:
    if len(_provider_health) <= _HEALTH_REGISTRY_LIMIT:
        return
    for key, entry in list(_provider_health.items()):
        if not entry.half_open_in_flight and now - entry.last_touched > _HEALTH_RETENTION_SECONDS:
            _provider_health.pop(key, None)
    for key, entry in list(_provider_health.items()):
        if len(_provider_health) <= _HEALTH_REGISTRY_LIMIT // 2:
            break
        if not entry.half_open_in_flight and now >= entry.blocked_until:
            _provider_health.pop(key, None)
    while len(_provider_health) > _HEALTH_REGISTRY_LIMIT:
        candidates = (
            (key, entry.last_touched)
            for key, entry in _provider_health.items()
            if not entry.half_open_in_flight
        )
        oldest = min(candidates, key=lambda item: item[1], default=None)
        if oldest is None:
            break
        _provider_health.pop(oldest[0], None)


def _record_provider_health_failure(
    cfg: dict[str, Any],
    policy: FailoverPolicy,
    *,
    configuration_failure: bool,
    candidate_permanent: bool,
    now: float | None = None,
) -> None:
    if not cfg.get("failover_managed"):
        return
    current = time.monotonic() if now is None else now
    key = _health_candidate_key(cfg)
    immediate = candidate_permanent
    cooldown = min(policy.candidate_cooldown_seconds, max(policy.max_delay_seconds, 30.0))
    if configuration_failure:
        key = _health_profile_key(cfg)
        cooldown = policy.profile_cooldown_seconds
        immediate = True
    elif candidate_permanent:
        cooldown = policy.candidate_cooldown_seconds

    with _health_lock:
        entry = _provider_health.setdefault(key, _HealthEntry())
        was_half_open = entry.half_open_in_flight and entry.blocked_until > 0
        entry.half_open_in_flight = False
        entry.consecutive_failures += 1
        entry.last_touched = current
        if immediate or was_half_open or entry.consecutive_failures >= _TRANSIENT_FAILURE_THRESHOLD:
            entry.blocked_until = current + max(5.0, cooldown)

        other_key = _health_profile_key(cfg) if not configuration_failure else _health_candidate_key(cfg)
        other = _provider_health.get(other_key)
        if other is not None and other.half_open_in_flight:
            other.half_open_in_flight = False
            other.last_touched = current
        _prune_provider_health_locked(current)


def _configuration_failure_is_candidate_scoped(exc: BaseException, cfg: dict[str, Any]) -> bool:
    return bool(
        isinstance(exc, LLMProviderError)
        and exc.status_code == 403
        and cfg.get(_CATALOG_AUTHENTICATED_KEY) is True
    )


def _reset_provider_health_for_tests() -> None:
    with _health_lock:
        _provider_health.clear()


def _is_provider_configuration_error(exc: BaseException) -> bool:
    if isinstance(exc, LLMProviderError):
        return exc.is_configuration_error
    response = getattr(exc, "response", None)
    status_code = getattr(response, "status_code", None)
    if status_code is None:
        status_code = getattr(exc, "status_code", None)
    try:
        return int(status_code or 0) in (401, 403)
    except (TypeError, ValueError):
        return False


def _normalize_failover_exception(
    exc: BaseException,
    candidate: dict[str, Any],
) -> BaseException:
    """Normalize SDK HTTP errors before deciding candidate or profile scope.

    LangChain and Graphiti may surface an OpenAI SDK exception directly while
    the plain HTTP path already raises ``LLMProviderError``. Keeping the two
    paths on the same contract prevents a model-scoped relay 403 from being
    mistaken for a profile-wide credential failure.
    """
    provider_error = llm_provider_error_from_exception(exc, candidate)
    return provider_error if provider_error is not None else exc


def _next_unblocked_candidate(
    candidates: list[dict[str, Any]],
    cursor: int,
    blocked_profiles: set[str],
    blocked_candidates: set[str] | None = None,
) -> tuple[dict[str, Any] | None, int]:
    blocked_candidates = blocked_candidates or set()
    for _ in range(len(candidates)):
        candidate = candidates[cursor % len(candidates)]
        cursor += 1
        if (
            _provider_profile_identity(candidate) not in blocked_profiles
            and _provider_candidate_identity(candidate) not in blocked_candidates
        ):
            return candidate, cursor
    return None, cursor


def _next_healthy_candidate(
    candidates: list[dict[str, Any]],
    cursor: int,
    blocked_profiles: set[str],
    blocked_candidates: set[str],
    policy: FailoverPolicy,
) -> tuple[dict[str, Any] | None, int, float]:
    earliest_retry = 0.0
    for _ in range(len(candidates)):
        candidate = candidates[cursor % len(candidates)]
        cursor += 1
        if (
            _provider_profile_identity(candidate) in blocked_profiles
            or _provider_candidate_identity(candidate) in blocked_candidates
        ):
            continue
        available, retry_delay = _try_acquire_provider_health(candidate)
        if not available:
            earliest_retry = min(earliest_retry or retry_delay, retry_delay)
            continue
        return candidate, cursor, earliest_retry
    return None, cursor, earliest_retry


def _successful_result(result: tuple[str, dict[str, Any]]) -> bool:
    return bool(str(result[0] or "").strip())


def _provider_health_cooldown_error(retry_delay: float) -> LLMProviderError:
    return LLMProviderError(
        503,
        "all configured model candidates are cooling down",
        retry_after_seconds=max(1.0, retry_delay),
        preserve_task_attempt=True,
    )


def _failover_exhausted_error(
    last_error: BaseException | None,
    attempts: int,
    candidates: int,
    *,
    all_profiles_misconfigured: bool,
) -> LLMFailoverExhaustedError:
    retry_after = 0.0
    if isinstance(last_error, LLMProviderError):
        retry_after = last_error.retry_after_seconds
    return LLMFailoverExhaustedError(
        attempts,
        candidates,
        all_profiles_misconfigured=all_profiles_misconfigured,
        retry_after_seconds=retry_after,
    )


def execute_with_failover_sync(
    cfg: dict[str, Any],
    invoke: Callable[[dict[str, Any]], T],
) -> tuple[T, dict[str, Any]]:
    candidates, policy = build_failover_candidates(cfg)
    attempt_limit = 1 + policy.retry_count if policy.enabled else 1
    attempted_models: list[str] = []
    last_error: Exception | None = None
    last_candidate: dict[str, Any] | None = None
    blocked_profiles: set[str] = set()
    blocked_candidates: set[str] = set()
    candidate_cursor = 0
    backoff_retry_number = 0
    attempt = 0
    last_failure_configuration = False
    last_failure_permanent = False
    candidate_profiles = {
        _provider_profile_identity(candidate) for candidate in candidates
    }
    misconfigured_profiles: set[str] = set()
    had_non_configuration_failure = False
    while attempt < attempt_limit:
        candidate, candidate_cursor, health_retry = _next_healthy_candidate(
            candidates, candidate_cursor, blocked_profiles, blocked_candidates, policy,
        )
        if candidate is None:
            if attempt == 0 and health_retry > 0:
                raise _provider_health_cooldown_error(health_retry)
            break
        if attempt and not last_failure_configuration and not last_failure_permanent:
            backoff_retry_number += 1
            delay = failover_backoff(policy, backoff_retry_number)
            logger.warning(
                "Retrying sidecar LLM request with failover candidate retry=%d/%d backoff=%.3fs",
                attempt, policy.retry_count, delay,
            )
            time.sleep(delay)
        attempted_models.append(str(candidate.get("model") or ""))
        last_candidate = candidate
        try:
            result = invoke(candidate)
            _record_provider_health_success(candidate)
            return result, {
                "failover_attempts": attempt,
                "failover_models": list(attempted_models),
            }
        except Exception as exc:
            attempt += 1
            failure = _normalize_failover_exception(exc, candidate)
            last_error = failure if isinstance(failure, Exception) else exc
            if not is_llm_failover_error(failure):
                _release_provider_health_probe(candidate)
                if failure is not exc:
                    raise failure from None
                raise
            configuration_failure = _is_provider_configuration_error(failure)
            candidate_permanent = is_llm_candidate_permanent_error(failure)
            if configuration_failure and _configuration_failure_is_candidate_scoped(failure, candidate):
                configuration_failure = False
                candidate_permanent = True
            last_failure_configuration = configuration_failure
            last_failure_permanent = candidate_permanent
            if configuration_failure or candidate_permanent:
                _record_provider_health_failure(
                    candidate,
                    policy,
                    configuration_failure=configuration_failure,
                    candidate_permanent=candidate_permanent,
                )
            else:
                _release_provider_health_probe(candidate)
            if configuration_failure:
                blocked_profiles.add(_provider_profile_identity(candidate))
                misconfigured_profiles.add(_provider_profile_identity(candidate))
            elif candidate_permanent:
                blocked_candidates.add(_provider_candidate_identity(candidate))
            else:
                had_non_configuration_failure = True
    if last_error is None:
        raise LLMProviderError(503, "no available model candidate")
    if isinstance(last_error, ModelIdentityError):
        # A strict identity failure may rotate to another explicitly configured
        # candidate, but exhausting that set must preserve the truthful cause.
        # Recasting it as a transient 503 would invite an outer retry of the
        # same substituted model and hide the provider contract violation.
        raise last_error
    if last_candidate is not None and not last_failure_configuration and not last_failure_permanent:
        _record_provider_health_failure(
            last_candidate,
            policy,
            configuration_failure=False,
            candidate_permanent=False,
        )
    raise _failover_exhausted_error(
        last_error,
        len(attempted_models),
        len(candidates),
        all_profiles_misconfigured=(
            bool(candidate_profiles)
            and not had_non_configuration_failure
            and candidate_profiles == misconfigured_profiles
        ),
    )


async def execute_with_failover_async(
    cfg: dict[str, Any],
    invoke: Callable[[dict[str, Any]], Awaitable[T]],
) -> tuple[T, dict[str, Any]]:
    candidates, policy = await asyncio.to_thread(build_failover_candidates, cfg)
    attempt_limit = 1 + policy.retry_count if policy.enabled else 1
    attempted_models: list[str] = []
    last_error: Exception | None = None
    last_candidate: dict[str, Any] | None = None
    blocked_profiles: set[str] = set()
    blocked_candidates: set[str] = set()
    candidate_cursor = 0
    backoff_retry_number = 0
    attempt = 0
    last_failure_configuration = False
    last_failure_permanent = False
    candidate_profiles = {
        _provider_profile_identity(candidate) for candidate in candidates
    }
    misconfigured_profiles: set[str] = set()
    had_non_configuration_failure = False
    while attempt < attempt_limit:
        candidate, candidate_cursor, health_retry = _next_healthy_candidate(
            candidates, candidate_cursor, blocked_profiles, blocked_candidates, policy,
        )
        if candidate is None:
            if attempt == 0 and health_retry > 0:
                raise _provider_health_cooldown_error(health_retry)
            break
        if attempt and not last_failure_configuration and not last_failure_permanent:
            backoff_retry_number += 1
            delay = failover_backoff(policy, backoff_retry_number)
            logger.warning(
                "Retrying sidecar LLM request with failover candidate retry=%d/%d backoff=%.3fs",
                attempt, policy.retry_count, delay,
            )
            await asyncio.sleep(delay)
        attempted_models.append(str(candidate.get("model") or ""))
        last_candidate = candidate
        try:
            result = await invoke(candidate)
            _record_provider_health_success(candidate)
            return result, {
                "failover_attempts": attempt,
                "failover_models": list(attempted_models),
            }
        except Exception as exc:
            attempt += 1
            failure = _normalize_failover_exception(exc, candidate)
            last_error = failure if isinstance(failure, Exception) else exc
            if not is_llm_failover_error(failure):
                _release_provider_health_probe(candidate)
                if failure is not exc:
                    raise failure from None
                raise
            configuration_failure = _is_provider_configuration_error(failure)
            candidate_permanent = is_llm_candidate_permanent_error(failure)
            if configuration_failure and _configuration_failure_is_candidate_scoped(failure, candidate):
                configuration_failure = False
                candidate_permanent = True
            last_failure_configuration = configuration_failure
            last_failure_permanent = candidate_permanent
            if configuration_failure or candidate_permanent:
                _record_provider_health_failure(
                    candidate,
                    policy,
                    configuration_failure=configuration_failure,
                    candidate_permanent=candidate_permanent,
                )
            else:
                _release_provider_health_probe(candidate)
            if configuration_failure:
                blocked_profiles.add(_provider_profile_identity(candidate))
                misconfigured_profiles.add(_provider_profile_identity(candidate))
            elif candidate_permanent:
                blocked_candidates.add(_provider_candidate_identity(candidate))
            else:
                had_non_configuration_failure = True
    if last_error is None:
        raise LLMProviderError(503, "no available model candidate")
    if isinstance(last_error, ModelIdentityError):
        raise last_error
    if last_candidate is not None and not last_failure_configuration and not last_failure_permanent:
        _record_provider_health_failure(
            last_candidate,
            policy,
            configuration_failure=False,
            candidate_permanent=False,
        )
    raise _failover_exhausted_error(
        last_error,
        len(attempted_models),
        len(candidates),
        all_profiles_misconfigured=(
            bool(candidate_profiles)
            and not had_non_configuration_failure
            and candidate_profiles == misconfigured_profiles
        ),
    )


def invoke_with_failover_sync(
    cfg: dict[str, Any],
    invoke: Callable[[dict[str, Any]], tuple[str, dict[str, Any]]],
) -> tuple[str, dict[str, Any]]:
    def invoke_text(candidate: dict[str, Any]) -> tuple[str, dict[str, Any]]:
        result = invoke(candidate)
        if not _successful_result(result):
            raise LLMProviderError(502, "provider returned no text content")
        return result

    result, failover_metadata = execute_with_failover_sync(cfg, invoke_text)
    text, metadata = result
    merged_metadata = dict(metadata or {})
    merged_metadata.update(failover_metadata)
    return text, merged_metadata


async def invoke_with_failover_async(
    cfg: dict[str, Any],
    invoke: Callable[[dict[str, Any]], Awaitable[tuple[str, dict[str, Any]]]],
) -> tuple[str, dict[str, Any]]:
    async def invoke_text(candidate: dict[str, Any]) -> tuple[str, dict[str, Any]]:
        result = await invoke(candidate)
        if not _successful_result(result):
            raise LLMProviderError(502, "provider returned no text content")
        return result

    result, failover_metadata = await execute_with_failover_async(cfg, invoke_text)
    text, metadata = result
    merged_metadata = dict(metadata or {})
    merged_metadata.update(failover_metadata)
    return text, merged_metadata
