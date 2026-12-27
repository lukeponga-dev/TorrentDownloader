"""Generate icon.ico / icon.png for Torrent Downloader (requires Pillow)."""
from PIL import Image, ImageDraw

S = 256
img = Image.new("RGBA", (S, S), (0, 0, 0, 0))
d = ImageDraw.Draw(img)
for y in range(S):
    t = y / S
    r = int(124 + (0 - 124) * t)
    g = int(92 + (194 - 92) * t)
    b = int(255 + (168 - 255) * t)
    d.line([(0, y), (S, y)], fill=(r, g, b, 255))
mask = Image.new("L", (S, S), 0)
ImageDraw.Draw(mask).rounded_rectangle([4, 4, S - 5, S - 5], radius=52, fill=255)
img.putalpha(mask)
d = ImageDraw.Draw(img)
cx = S // 2
d.rounded_rectangle([cx - 26, 48, cx + 26, 138], radius=10, fill=(255, 255, 255, 255))
d.polygon([(cx - 62, 118), (cx + 62, 118), (cx, 192)], fill=(255, 255, 255, 255))
d.rounded_rectangle([52, 204, S - 52, 224], radius=10, fill=(255, 255, 255, 235))
img.save("icon.ico", sizes=[(16, 16), (24, 24), (32, 32), (48, 48), (64, 64), (128, 128), (256, 256)])
img.save("icon.png")
print("icon.ico and icon.png written")
