"""Drives the web page in headless Chrome. The service must already be running.

BASE_URL says where it is (default http://127.0.0.1:8080).
"""
import json
import os
import urllib.request

import pytest
from selenium import webdriver
from selenium.webdriver.common.by import By
from selenium.webdriver.support import expected_conditions as EC
from selenium.webdriver.support.ui import WebDriverWait

BASE = os.environ.get("BASE_URL", "http://127.0.0.1:8080")


def get(path):
    with urllib.request.urlopen(BASE + path) as r:
        return json.load(r)


@pytest.fixture(scope="session")
def driver():
    options = webdriver.ChromeOptions()
    options.add_argument("--headless=new")
    options.add_argument("--window-size=1200,1000")
    d = webdriver.Chrome(options=options)
    yield d
    d.quit()


class Page:
    def __init__(self, driver):
        self.driver = driver
        driver.get(BASE)

    def field(self, form, name):
        return self.driver.find_element(By.CSS_SELECTOR, f"#{form} [name={name}]")

    def button(self, form):
        return self.driver.find_element(By.CSS_SELECTOR, f"#{form} button")

    def submit(self, form, **values):
        for name, value in values.items():
            self.field(form, name).clear()
            self.field(form, name).send_keys(value)
        self.button(form).click()

    def wait_for(self, element, text):
        WebDriverWait(self.driver, 5).until(EC.text_to_be_present_in_element((By.ID, element), text))

    def create(self, name):
        self.submit("create", name=name)
        # Not the message: the one from the wallet before would still be there.
        self.wait_for("name", name)
        return self.driver.find_element(By.ID, "number").text


@pytest.fixture
def page(driver):
    return Page(driver)


@pytest.fixture
def wallets(page):
    """Ravi with nothing, then Asha with 100 rupees, whose wallet stays open."""
    ravi = page.create("Ravi")
    asha = page.create("Asha")
    page.submit("deposit", amount="100")
    page.wait_for("balance", "₹100.00")
    return asha, ravi


def test_t16_send_money(page, wallets):
    asha, ravi = wallets
    page.submit("send", to=ravi, amount="30.50")
    page.wait_for("balance", "₹69.50")
    assert get(f"/wallets/{ravi}")["balance_paise"] == 3050
    first_row = page.driver.find_element(By.CSS_SELECTOR, "#history tr").text
    assert f"wallet {ravi}" in first_row and "−₹30.50" in first_row


def test_t17_press_send_twice(page, wallets):
    asha, ravi = wallets
    page.field("send", "to").send_keys(ravi)
    page.field("send", "amount").send_keys("10")
    # Both clicks happen before the first answer can come back. Count the requests
    # too: this test means nothing if the second click never reached the service.
    page.driver.execute_script("""
        window.posts = 0; window.answers = 0;
        const real = window.fetch;
        window.fetch = (...a) => {
            if (a[0] !== '/transfers') return real(...a);
            window.posts++;
            return real(...a).finally(() => window.answers++);
        };
        const send = document.querySelector('#send button');
        send.click(); send.click();
    """)
    WebDriverWait(page.driver, 5).until(lambda d: d.execute_script("return window.answers") == 2)
    page.wait_for("balance", "₹90.00")
    assert page.driver.execute_script("return window.posts") == 2
    assert get(f"/wallets/{ravi}")["balance_paise"] == 1000


def test_not_enough_money_is_explained(page, wallets):
    asha, ravi = wallets
    page.submit("send", to=ravi, amount="100.01")
    page.wait_for("message", "not enough money")
    # A refusal must not block a later, correct payment.
    page.submit("send", to=ravi, amount="100")
    page.wait_for("balance", "₹0.00")


@pytest.mark.parametrize("amount", ["0", "1.234", "-5", "abc"])
def test_bad_amount_is_not_sent(page, wallets, amount):
    asha, ravi = wallets
    page.submit("send", to=ravi, amount=amount)
    page.wait_for("message", "Enter an amount")
    assert get(f"/wallets/{asha}")["balance_paise"] == 10000


def test_name_is_shown_as_text_not_html(page):
    page.create("<img src=x onerror=alert(1)>")
    assert page.driver.find_element(By.ID, "name").text == "<img src=x onerror=alert(1)>"


def test_lost_refresh_does_not_look_like_a_failed_payment(page, wallets):
    asha, ravi = wallets
    page.driver.execute_script("""
        const real = window.fetch;
        window.fetch = (...a) => a[0] === '/transfers' ? real(...a) : Promise.reject(new Error('offline'));
    """)
    page.submit("send", to=ravi, amount="10")
    page.wait_for("message", "₹10.00 sent")


def test_retry_after_lost_answer_pays_once(page, wallets):
    asha, ravi = wallets
    # The payment reaches the service, but its answer never comes back.
    page.driver.execute_script("""
        const real = window.fetch; let lost = false;
        window.fetch = async (...a) => {
            const r = await real(...a);
            if (a[0] === '/transfers' && !lost) { lost = true; throw new Error('connection lost'); }
            return r;
        };
    """)
    page.submit("send", to=ravi, amount="10")
    page.wait_for("message", "connection lost")
    page.button("send").click()
    page.wait_for("message", "₹10.00 sent")
    assert get(f"/wallets/{ravi}")["balance_paise"] == 1000


def test_open_unknown_wallet(page):
    page.submit("open", id="999999999")
    page.wait_for("message", "wallet not found")
