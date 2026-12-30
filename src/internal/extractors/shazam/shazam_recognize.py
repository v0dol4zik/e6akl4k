"""Return only recognition metadata; audio decoding is bounded by the Go caller."""

import asyncio
import json
import sys


def exception_status(error):
    """Map provider failures to stable, non-sensitive statuses for the Go caller."""
    name = type(error).__name__
    module = type(error).__module__
    if name in {"RateLimited", "TooManyRequests"}:
        return "transient"
    if name in {
        "BadResponseStatus", "BadContentType", "FailedDecodeJson",
        "ClientConnectionError", "ClientConnectorError", "ServerTimeoutError",
        "ServerDisconnectedError", "TimeoutError", "TimeoutErrorOSError",
    } or module.startswith("aiohttp"):
        return "transient"
    if name in {"DecodeError", "InvalidData", "UnsupportedAudioFormat"}:
        return "invalid_audio"
    return "error"


async def recognize(path, timeout_seconds, windows):
    from aiohttp_retry import ExponentialRetry
    from shazamio import HTTPClient, Shazam

    class RecognitionHTTPClient(HTTPClient):
        async def request(self, method, url, *args, **kwargs):
            # A JSON error response from the service is not an unrecognized song.
            kwargs["raise_for_status"] = True
            return await super().request(method, url, *args, **kwargs)

    client = RecognitionHTTPClient(
        retry_options=ExponentialRetry(attempts=2, max_timeout=2, statuses={429, 500, 502, 503, 504})
    )
    try:
        shazam = Shazam(http_client=client)
        try:
            while True:
                result = await recognize_window(shazam, path, timeout_seconds)
                print(json.dumps(result, ensure_ascii=False), flush=True)
                if not windows or result["status"] == "unavailable":
                    return
                line = sys.stdin.readline()
                if not line:
                    return
                path = json.loads(line)
        finally:
            await shazam.close()
    finally:
        await client.close()


async def recognize_window(shazam, path, timeout_seconds):
    try:
        result = await asyncio.wait_for(
            shazam.recognize(path, max_skew=1e-3), timeout=timeout_seconds
        )
    except ImportError:
        return {"status": "unavailable"}
    except (TimeoutError, asyncio.TimeoutError):
        return {"status": "timeout"}
    except Exception as error:
        return {"status": exception_status(error)}
    if not isinstance(result, dict):
        return {"status": "error"}
    track = result.get("track")
    if not isinstance(track, dict) or not track.get("title"):
        return {"status": "not_found"}
    title = track.get("title")
    artist = track.get("subtitle", "")
    if not isinstance(title, str) or not isinstance(artist, str):
        return {"status": "error"}
    return {"status": "ok", "title": title.strip()[:200], "artist": artist.strip()[:200]}


def main():
    # shazamio 0.9.0 supports Python 3.10 through 3.15.
    if not (3, 10) <= sys.version_info[:2] < (3, 16):
        print(json.dumps({"status": "unavailable"}))
        return
    try:
        timeout_seconds = 35
        if len(sys.argv) > 2:
            try:
                timeout_seconds = max(5, min(35, int(sys.argv[2])))
            except ValueError:
                pass
        asyncio.run(recognize(sys.argv[1], timeout_seconds, sys.argv[3:] == ["--windows"]))
        return
    except ImportError:
        result = {"status": "unavailable"}
    except (TimeoutError, asyncio.TimeoutError):
        result = {"status": "timeout"}
    except Exception as error:
        # Paths, signed URLs and provider responses must never enter bot messages or logs.
        result = {"status": exception_status(error)}
    print(json.dumps(result, ensure_ascii=False))


if __name__ == "__main__":
    main()
