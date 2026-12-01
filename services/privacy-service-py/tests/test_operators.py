from fastapi.testclient import TestClient

from app.main import app

client = TestClient(app)

TEXT = "Please write to a@example.com about the invoice."


def _post(operators=None, text=TEXT):
    body = {"requestId": "req-ops", "tenantId": "tenant-ops", "text": text}
    if operators is not None:
        body["operators"] = operators
    return client.post("/anonymize", json=body)


def test_token_operator_is_accepted():
    response = _post({"DEFAULT": {"type": "token"}})

    assert response.status_code == 200
    assert "a@example.com" not in response.json()["anonymized_text"]


def test_token_operator_per_entity_is_accepted():
    response = _post({"EMAIL_ADDRESS": {"type": "token"}, "DEFAULT": {"type": "token"}})

    assert response.status_code == 200


def test_default_operators_when_omitted():
    response = _post()

    assert response.status_code == 200
    assert response.json()["mappings"][0]["original"] == "a@example.com"


def test_replace_operator_is_rejected_naming_the_operator():
    response = _post({"DEFAULT": {"type": "replace", "new_value": "<REDACTED>"}})

    assert response.status_code == 422
    assert "replace" in response.text
    assert "a@example.com" not in response.text


def test_invalid_operator_for_entity_type_is_rejected():
    response = _post({"EMAIL_ADDRESS": {"type": "mask"}})

    assert response.status_code == 422
    assert "mask" in response.text


def test_rejection_does_not_echo_text_via_new_value():
    response = _post({"DEFAULT": {"type": "replace", "new_value": TEXT}})

    assert response.status_code == 422
    assert TEXT not in response.text
    assert "a@example.com" not in response.text


def test_rejection_does_not_echo_text_via_operator_type():
    secret = "dato confidencial"
    response = _post({"DEFAULT": {"type": secret}}, text=secret)

    assert response.status_code == 422
    assert secret not in response.text


def test_rejection_does_not_echo_text_via_operator_key():
    secret = "dato confidencial"
    response = _post({secret: {"type": "replace"}}, text=secret)

    assert response.status_code == 422
    assert secret not in response.text


def test_rejection_does_not_echo_type_that_is_part_of_text():
    response = _post({"DEFAULT": {"type": "invoice"}})

    assert response.status_code == 422
    assert "invoice" not in response.text
