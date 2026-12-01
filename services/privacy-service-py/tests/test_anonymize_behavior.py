import logging
import re

import pytest
from fastapi.testclient import TestClient

from app.main import app

client = TestClient(app)

EMAIL_1 = "a@example.com"
EMAIL_2 = "b@example.org"
TWO_EMAILS_TEXT = f"Please write to {EMAIL_1} and also to {EMAIL_2} about the invoice."
NO_PII_TEXT = "the quick brown fox jumps over the lazy dog"
TOKEN_RE = re.compile(r"\[\[AUG:[A-Z_]+:\d+\]\]")


def _payload(text, **overrides):
    payload = {"requestId": "req-behavior", "tenantId": "tenant-behavior", "text": text}
    payload.update(overrides)
    return payload


def _anonymize(text, **overrides):
    response = client.post("/anonymize", json=_payload(text, **overrides))
    assert response.status_code == 200, response.text
    return response.json()


def _email_mappings(data):
    return [m for m in data["mappings"] if m["entity_type"] == "EMAIL_ADDRESS"]


def test_no_pii_text_is_returned_unchanged():
    data = _anonymize(NO_PII_TEXT)

    assert data["anonymized_text"] == NO_PII_TEXT
    assert data["mappings"] == []
    assert data["stats"]["entities_total"] == 0
    assert data["stats"]["entities_by_type"] == {}


def test_two_emails_get_sequential_tokens_in_order_of_appearance():
    data = _anonymize(TWO_EMAILS_TEXT)

    emails = _email_mappings(data)
    assert [m["token"] for m in emails] == [
        "[[AUG:EMAIL_ADDRESS:1]]",
        "[[AUG:EMAIL_ADDRESS:2]]",
    ]
    assert [m["original"] for m in emails] == [EMAIL_1, EMAIL_2]
    assert all(m["entity_type"] == "EMAIL_ADDRESS" for m in emails)

    anonymized = data["anonymized_text"]
    assert anonymized.index("[[AUG:EMAIL_ADDRESS:1]]") < anonymized.index(
        "[[AUG:EMAIL_ADDRESS:2]]"
    )


def test_repeated_email_reuses_token_and_has_single_mapping():
    text = f"Write to {EMAIL_1} today, and again to {EMAIL_1} tomorrow."
    data = _anonymize(text)

    emails = _email_mappings(data)
    assert [m["token"] for m in emails] == ["[[AUG:EMAIL_ADDRESS:1]]"]
    assert [m["original"] for m in emails] == [EMAIL_1]
    assert data["anonymized_text"].count("[[AUG:EMAIL_ADDRESS:1]]") == 2
    assert EMAIL_1 not in data["anonymized_text"]
    assert data["stats"]["entities_by_type"]["EMAIL_ADDRESS"] == 2


def test_distinct_emails_with_repeat_keep_first_appearance_numbering():
    text = f"Write to {EMAIL_1} or {EMAIL_2}, and again to {EMAIL_1}."
    data = _anonymize(text)

    emails = _email_mappings(data)
    assert [m["token"] for m in emails] == [
        "[[AUG:EMAIL_ADDRESS:1]]",
        "[[AUG:EMAIL_ADDRESS:2]]",
    ]
    assert [m["original"] for m in emails] == [EMAIL_1, EMAIL_2]
    assert TOKEN_RE.findall(data["anonymized_text"]) == [
        "[[AUG:EMAIL_ADDRESS:1]]",
        "[[AUG:EMAIL_ADDRESS:2]]",
        "[[AUG:EMAIL_ADDRESS:1]]",
    ]

    restored = data["anonymized_text"]
    for mapping in data["mappings"]:
        restored = restored.replace(mapping["token"], mapping["original"])
    assert restored == text


def test_mapping_originals_match_source_spans_in_order():
    data = _anonymize(TWO_EMAILS_TEXT)

    # Every mapping original must be a real, non-overlapping slice of the input,
    # listed in order of appearance (overlapping detections are filtered out).
    cursor = 0
    for mapping in data["mappings"]:
        position = TWO_EMAILS_TEXT.find(mapping["original"], cursor)
        assert position >= cursor, mapping
        cursor = position + len(mapping["original"])


def test_round_trip_reconstructs_original_text():
    data = _anonymize(TWO_EMAILS_TEXT)
    assert data["mappings"], "expected at least the email mappings"

    restored = data["anonymized_text"]
    for mapping in data["mappings"]:
        restored = restored.replace(mapping["token"], mapping["original"])
    assert restored == TWO_EMAILS_TEXT


def test_no_original_value_remains_in_anonymized_text():
    data = _anonymize(TWO_EMAILS_TEXT)

    for mapping in data["mappings"]:
        assert mapping["original"] not in data["anonymized_text"]
    assert EMAIL_1 not in data["anonymized_text"]
    assert EMAIL_2 not in data["anonymized_text"]


def test_tokens_are_unique_and_appear_exactly_once():
    data = _anonymize(TWO_EMAILS_TEXT)

    tokens = [m["token"] for m in data["mappings"]]
    assert len(tokens) == len(set(tokens))
    for token in tokens:
        assert data["anonymized_text"].count(token) == 1
    # No stray tokens beyond those listed in the mappings.
    assert sorted(TOKEN_RE.findall(data["anonymized_text"])) == sorted(tokens)


def test_stats_count_detected_emails():
    data = _anonymize(TWO_EMAILS_TEXT)

    assert data["stats"]["entities_by_type"].get("EMAIL_ADDRESS", 0) >= 2
    assert data["stats"]["entities_total"] >= 2


@pytest.mark.parametrize("missing", ["text", "tenantId"])
def test_missing_required_field_returns_422(missing):
    payload = _payload(TWO_EMAILS_TEXT)
    del payload[missing]

    response = client.post("/anonymize", json=payload)
    assert response.status_code == 422


def test_missing_request_id_returns_422():
    payload = _payload(TWO_EMAILS_TEXT)
    del payload["requestId"]

    response = client.post("/anonymize", json=payload)
    assert response.status_code == 422


def test_operators_are_optional():
    payload = _payload(TWO_EMAILS_TEXT)
    assert "operators" not in payload

    response = client.post("/anonymize", json=payload)
    assert response.status_code == 200
    data = response.json()
    assert "[[AUG:EMAIL_ADDRESS:1]]" in data["anonymized_text"]
    assert EMAIL_1 not in data["anonymized_text"]


def test_logs_contain_ids_but_never_raw_text_or_email(caplog):
    text = f"Contact {EMAIL_1} for the confidential roadmap."
    with caplog.at_level(logging.INFO, logger="privacy-service"):
        data = _anonymize(text, requestId="req-log-123", tenantId="tenant-log-456")

    assert EMAIL_1 not in data["anonymized_text"]
    output = caplog.text
    assert "req-log-123" in output
    assert "tenant-log-456" in output
    assert EMAIL_1 not in output
    assert text not in output
    assert "confidential roadmap" not in output
