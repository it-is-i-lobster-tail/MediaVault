// Launches a plain Chromium (outside the test runner, so no configured trust)
// and prints the navigation error for the console URL.
import { chromium } from '@playwright/test';
const browser = await chromium.launch();
try {
  const page = await browser.newPage();
  await page.goto(process.argv[2]).then(
    () => console.log('LOADED'),
    (e) => console.log(e.message.split('\n')[0]),
  );
} finally {
  await browser.close();
}
