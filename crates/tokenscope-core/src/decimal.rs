//! 使用十进制原文的精确费用，以及仅供日汇总判定使用的精确有理数。
//!
//! 输入、算术中间值和对外输出分别使用不同范围。对非负费用仅在加总完成后
//! 检查输出上限，避免分组或累加次序改变相同输入集合的成败。

use std::borrow::Cow;
use std::cmp::Ordering;
use std::fmt;
use std::str::FromStr;

use serde::{Deserialize, Deserializer, Serialize, Serializer};
use serde_json::value::RawValue;

use crate::bigint::BigUint;

const INPUT: Bounds = Bounds {
    msb: 308,
    lsb: -308,
    digits: 128,
};
// CCS 历史导入和外置 TOML 接受过 f64 次正规数，最小非零值落在 10^-324 量级。
// 允许该量级保留完整的输入有效位，但不放宽在线报价的输入边界。
const MIN_LEGACY_INPUT_MSB: i32 = -324;
const LEGACY_INPUT: Bounds = Bounds {
    lsb: MIN_LEGACY_INPUT_MSB - (INPUT.digits as i32 - 1),
    ..INPUT
};
const OUTPUT: Bounds = Bounds {
    msb: 1000,
    lsb: -1000,
    digits: 2001,
};
// 两端最低/最高位同时出现时，整个十进制位区间宽度是 2049（含端点）。
const INTERMEDIATE: Bounds = Bounds {
    msb: 1024,
    lsb: -1024,
    digits: 2049,
};
const MAX_TEXT_BYTES: usize = 4096;

#[derive(Clone, Copy)]
struct Bounds {
    msb: i32,
    lsb: i32,
    digits: usize,
}

impl Bounds {
    fn check(self, lsb: i32, digits: usize) -> Result<(), DecimalError> {
        if lsb < self.lsb
            || digits > self.digits
            || i64::from(lsb) + digits as i64 - 1 > i64::from(self.msb)
        {
            return Err(DecimalError::OutOfBounds);
        }
        Ok(())
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum DecimalError {
    Invalid,
    OutOfBounds,
}

impl fmt::Display for DecimalError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Invalid => f.write_str("非法的十进制数"),
            Self::OutOfBounds => f.write_str("十进制数超出支持范围"),
        }
    }
}

impl std::error::Error for DecimalError {}

/// JSON 同步价：空字符串和 null 表示未知，非法类型保留原始文本供同步诊断。
pub(crate) fn parse_sync_price(raw: Option<&RawValue>) -> Result<Option<Decimal>, String> {
    let Some(raw) = raw else {
        return Ok(None);
    };
    let text = raw.get();
    if text.len() > MAX_TEXT_BYTES {
        return Err(DecimalError::OutOfBounds.to_string());
    }
    if text == "null" {
        return Ok(None);
    }
    let price = if text.starts_with('"') {
        let value: String = serde_json::from_str(text).map_err(|error| error.to_string())?;
        let value = value.trim();
        if value.is_empty() {
            return Ok(None);
        }
        Decimal::parse_input(value).map_err(|error| format!("价格串非法 {value:?}: {error}"))?
    } else if matches!(text.as_bytes().first(), Some(b'-' | b'0'..=b'9')) {
        Decimal::parse_raw_json_number(text)
            .map_err(|error| format!("价格非法（须为有限非负）: {text}: {error}"))?
    } else {
        return Err(format!("价格类型非法（须为数字或数字字符串）: {text}"));
    };
    if price.is_negative() {
        return Err(format!("价格非法（须为有限非负）: {price}"));
    }
    Ok(Some(price))
}

/// 从 JSON 数字原文读取非负整数。小数和科学记数法仅在数学值正好为
/// 整数时接受，不能借浮点舍入落入整数区间。
pub(crate) fn raw_json_u64(raw: &RawValue) -> Option<u64> {
    let text = raw.get();
    if !text.starts_with(|c: char| c == '-' || c.is_ascii_digit()) {
        // 数字串或其它 JSON 类型不能用作上游分档条件。
        return None;
    }
    let value = Decimal::parse_input(text).ok()?;
    if value.neg {
        return None;
    }
    // 非零系数已去尾零，负指数意味着确实有非零的小数部分。
    let exponent = u32::try_from(value.exp10).ok()?;
    value
        .coeff
        .to_u64()?
        .checked_mul(10u64.checked_pow(exponent)?)
}

/// `coeff × 10^exp10` 的有符号十进制数。非零系数不含十进制尾零。
#[derive(Clone, PartialEq, Eq, Hash)]
pub struct Decimal {
    neg: bool,
    coeff: BigUint,
    exp10: i32,
}

impl Decimal {
    pub const ZERO: Self = Self {
        neg: false,
        coeff: BigUint::ZERO,
        exp10: 0,
    };

    pub fn is_zero(&self) -> bool {
        self.coeff.is_zero()
    }

    pub fn is_negative(&self) -> bool {
        self.neg
    }

    pub fn heap_bytes(&self) -> usize {
        self.coeff.heap_bytes()
    }

    /// 零返回 0，不将这个哨兵当作零的数学数量级进行比较。
    pub fn msb_exp10(&self) -> i32 {
        self.exp10 + (self.coeff.decimal_digits() - 1) as i32
    }

    pub fn lsb_exp10(&self) -> i32 {
        self.exp10
    }

    pub fn parse_input(text: &str) -> Result<Self, DecimalError> {
        Self::parse(text, INPUT, false)
    }

    /// CCS 源金额和外置价格兼容旧版可读的非零次正规量级，不经 f64 也不舍入。
    pub(crate) fn parse_legacy_input(text: &str) -> Result<Self, DecimalError> {
        let amount = Self::parse(text, LEGACY_INPUT, false)?;
        if !amount.is_zero() && amount.msb_exp10() < MIN_LEGACY_INPUT_MSB {
            return Err(DecimalError::OutOfBounds);
        }
        Ok(amount)
    }

    /// 读取已经规范化持久化的值；允许计算后的值宽于外部输入。
    pub fn parse_stored(text: &str) -> Result<Self, DecimalError> {
        Self::parse(text, OUTPUT, false)
    }

    /// 旧缓存可能把持久化值写成裸 JSON 数字，同样适用输出范围。
    pub(crate) fn parse_stored_json_number(text: &str) -> Result<Self, DecimalError> {
        Self::parse(text, OUTPUT, true)
    }

    pub fn parse_raw_json_number(text: &str) -> Result<Self, DecimalError> {
        Self::parse(text, INPUT, true)
    }

    pub fn parse_raw_toml_number(text: &str) -> Result<Self, DecimalError> {
        if text.len() > MAX_TEXT_BYTES {
            return Err(DecimalError::OutOfBounds);
        }
        // 旧外置价格文件也可使用 TOML 的十六、八和二进制整数。
        for (prefix, radix) in [("0x", 16), ("0o", 8), ("0b", 2)] {
            if let Some(digits) = text.strip_prefix(prefix) {
                let valid = |c: u8| char::from(c).is_digit(radix);
                let bytes = digits.as_bytes();
                if !bytes.iter().enumerate().all(|(i, &b)| {
                    valid(b)
                        || (b == b'_'
                            && i > 0
                            && valid(bytes[i - 1])
                            && bytes.get(i + 1).copied().is_some_and(valid))
                }) {
                    return Err(DecimalError::Invalid);
                }
                return u64::from_str_radix(&digits.replace('_', ""), radix)
                    .map(Self::from)
                    .map_err(|_| DecimalError::Invalid);
            }
        }
        if text.contains('_') {
            let bytes = text.as_bytes();
            if bytes.iter().enumerate().any(|(i, &b)| {
                b == b'_'
                    && !(i > 0
                        && bytes[i - 1].is_ascii_digit()
                        && bytes.get(i + 1).is_some_and(u8::is_ascii_digit))
            }) {
                return Err(DecimalError::Invalid);
            }
            Self::parse_legacy_input(&text.replace('_', ""))
        } else {
            Self::parse_legacy_input(text)
        }
    }

    pub fn from_raw_json(text: &str) -> Result<Self, DecimalError> {
        Self::parse_json(text, INPUT)
    }

    fn parse_json(text: &str, bounds: Bounds) -> Result<Self, DecimalError> {
        let text = text.trim_matches([' ', '\n', '\r', '\t']);
        if text.len() > MAX_TEXT_BYTES {
            return Err(DecimalError::OutOfBounds);
        }
        if text.starts_with('"') {
            let value: Cow<'_, str> =
                serde_json::from_str(text).map_err(|_| DecimalError::Invalid)?;
            Self::parse(&value, bounds, false)
        } else {
            Self::parse(text, bounds, true)
        }
    }

    fn parse(text: &str, bounds: Bounds, json: bool) -> Result<Self, DecimalError> {
        if text.len() > MAX_TEXT_BYTES {
            return Err(DecimalError::OutOfBounds);
        }
        let (neg, unsigned) = if let Some(s) = text.strip_prefix('-') {
            (true, s)
        } else if !json && let Some(s) = text.strip_prefix('+') {
            (false, s)
        } else {
            (false, text)
        };
        let (mantissa, exponent) = match unsigned.split_once(['e', 'E']) {
            Some((mantissa, exponent)) => {
                let exp = exponent
                    .parse::<i32>()
                    .map_err(|error| match error.kind() {
                        std::num::IntErrorKind::PosOverflow
                        | std::num::IntErrorKind::NegOverflow => DecimalError::OutOfBounds,
                        _ => DecimalError::Invalid,
                    })?;
                (mantissa, exp)
            }
            None => (unsigned, 0),
        };
        let fraction = mantissa.split_once('.');
        let (whole, fractional) = fraction.unwrap_or((mantissa, ""));
        if (whole.is_empty() && fractional.is_empty())
            || !whole
                .bytes()
                .chain(fractional.bytes())
                .all(|b| b.is_ascii_digit())
            || (json
                && (whole.is_empty()
                    || (whole.len() > 1 && whole.starts_with('0'))
                    || (fraction.is_some() && fractional.is_empty())))
        {
            return Err(DecimalError::Invalid);
        }
        let digits: Cow<'_, str> = if fractional.is_empty() {
            whole.into()
        } else {
            let mut digits = String::with_capacity(whole.len() + fractional.len());
            digits.push_str(whole);
            digits.push_str(fractional);
            digits.into()
        };
        let digits = digits.trim_start_matches('0');
        if digits.is_empty() {
            return Ok(Self::ZERO);
        }
        let coeff = digits.trim_end_matches('0');
        let exp10 =
            i64::from(exponent) - fractional.len() as i64 + (digits.len() - coeff.len()) as i64;
        let exp10 = i32::try_from(exp10).map_err(|_| DecimalError::OutOfBounds)?;
        bounds.check(exp10, coeff.len())?;
        let coeff = coeff.parse().map_err(|_| DecimalError::Invalid)?;
        Ok(Self { neg, coeff, exp10 })
    }

    fn normalized(neg: bool, mut coeff: BigUint, exp10: i32) -> Option<Self> {
        if coeff.is_zero() {
            return Some(Self::ZERO);
        }
        let exp10 = exp10.checked_add(i32::try_from(coeff.strip_trailing_decimal_zeros()).ok()?)?;
        Some(Self { neg, coeff, exp10 })
    }

    fn fits(&self, bounds: Bounds) -> Result<(), DecimalError> {
        bounds.check(self.exp10, self.coeff.decimal_digits())
    }

    fn in_intermediate(self) -> Option<Self> {
        self.fits(INTERMEDIATE).ok()?;
        Some(self)
    }

    pub fn validate_output_bounds(&self) -> Result<(), DecimalError> {
        self.fits(OUTPUT)
    }

    pub fn checked_add(&self, rhs: &Self) -> Option<Self> {
        self.checked_signed_add(rhs, rhs.neg)
    }

    pub fn checked_sub(&self, rhs: &Self) -> Option<Self> {
        self.checked_signed_add(rhs, !rhs.neg)
    }

    fn checked_signed_add(&self, rhs: &Self, rhs_neg: bool) -> Option<Self> {
        if rhs.is_zero() {
            return self.clone().in_intermediate();
        }
        if self.is_zero() {
            let mut out = rhs.clone();
            out.neg = rhs_neg;
            return out.in_intermediate();
        }
        // 对齐前先约束操作数，避免不受输入解析限制的任意精度整数导致巨大移位。
        self.fits(INTERMEDIATE).ok()?;
        rhs.fits(INTERMEDIATE).ok()?;
        let exp10 = self.exp10.min(rhs.exp10);
        let left = self.coeff.mul_pow10((self.exp10 - exp10) as usize);
        let right = rhs.coeff.mul_pow10((rhs.exp10 - exp10) as usize);
        let (neg, coeff) = signed_add(self.neg, left, rhs_neg, right);
        Self::normalized(neg, coeff, exp10)?.in_intermediate()
    }

    pub fn checked_mul(&self, rhs: &Self) -> Option<Self> {
        self.checked_mul_scaled(rhs, 0)
    }

    /// 将单位换算并入乘法指数，只校验已经换算的结果。
    pub fn checked_mul_scaled(&self, rhs: &Self, power: i32) -> Option<Self> {
        if self.is_zero() || rhs.is_zero() {
            return Some(Self::ZERO);
        }
        self.fits(INTERMEDIATE).ok()?;
        rhs.fits(INTERMEDIATE).ok()?;
        let exp10 =
            i32::try_from(i64::from(self.exp10) + i64::from(rhs.exp10) + i64::from(power)).ok()?;
        Self::normalized(self.neg ^ rhs.neg, self.coeff.mul_big(&rhs.coeff), exp10)?
            .in_intermediate()
    }

    pub fn checked_mul_pow10(&self, power: i32) -> Option<Self> {
        if self.is_zero() {
            return Some(Self::ZERO);
        }
        let shifted = Self {
            neg: self.neg,
            coeff: self.coeff.clone(),
            exp10: self.exp10.checked_add(power)?,
        };
        shifted.in_intermediate()
    }

    pub fn to_canonical_string(&self) -> String {
        self.to_string()
    }

    /// 仅供识别历史库中旧版本按 f64 格式持久化的相同金额，不用于计算。
    pub fn to_legacy_f64_string(&self) -> Option<String> {
        let legacy = self.to_string().parse::<f64>().ok()?;
        legacy.is_finite().then(|| legacy.to_string())
    }

    fn magnitude_cmp(&self, other: &Self) -> Ordering {
        match (self.is_zero(), other.is_zero()) {
            (true, true) => return Ordering::Equal,
            (true, false) => return Ordering::Less,
            (false, true) => return Ordering::Greater,
            (false, false) => {}
        }
        if self.exp10 == other.exp10 {
            return self.coeff.cmp(&other.coeff);
        }
        self.msb_exp10().cmp(&other.msb_exp10()).then_with(|| {
            if let (Some(left), Some(right)) = (self.coeff.to_u64(), other.coeff.to_u64()) {
                let exp = self.exp10.min(other.exp10);
                return (u128::from(left) * 10_u128.pow((self.exp10 - exp) as u32))
                    .cmp(&(u128::from(right) * 10_u128.pow((other.exp10 - exp) as u32)));
            }
            // 数量级相同，直接对齐高位，比较时补零而不分配移位结果。
            let left = self.coeff.to_string();
            let right = other.coeff.to_string();
            let len = left.len().max(right.len());
            left.bytes()
                .chain(std::iter::repeat(b'0'))
                .take(len)
                .cmp(right.bytes().chain(std::iter::repeat(b'0')).take(len))
        })
    }
}

fn signed_add(
    left_neg: bool,
    mut left: BigUint,
    right_neg: bool,
    right: BigUint,
) -> (bool, BigUint) {
    if left_neg == right_neg {
        left += right;
        (left_neg, left)
    } else {
        match left.cmp(&right) {
            Ordering::Less => (right_neg, right.checked_sub(&left).expect("right > left")),
            Ordering::Equal => (false, BigUint::ZERO),
            Ordering::Greater => (left_neg, left.checked_sub(&right).expect("left > right")),
        }
    }
}

impl Default for Decimal {
    fn default() -> Self {
        Self::ZERO
    }
}

impl From<BigUint> for Decimal {
    fn from(value: BigUint) -> Self {
        Self::normalized(false, value, 0).expect("可持有的整数指数不超过 i32")
    }
}

impl From<u64> for Decimal {
    fn from(value: u64) -> Self {
        Self::from(BigUint::from(value))
    }
}

impl From<u128> for Decimal {
    fn from(value: u128) -> Self {
        Self::from(BigUint::from(value))
    }
}

impl From<i32> for Decimal {
    fn from(value: i32) -> Self {
        Self::from(i64::from(value))
    }
}

impl From<i64> for Decimal {
    fn from(value: i64) -> Self {
        let mut out = Self::from(value.unsigned_abs());
        out.neg = value < 0;
        out
    }
}

impl FromStr for Decimal {
    type Err = DecimalError;

    fn from_str(text: &str) -> Result<Self, Self::Err> {
        Self::parse_input(text)
    }
}

impl Ord for Decimal {
    fn cmp(&self, other: &Self) -> Ordering {
        match (self.neg, other.neg) {
            (false, false) => self.magnitude_cmp(other),
            (true, true) => other.magnitude_cmp(self),
            _ => other.neg.cmp(&self.neg),
        }
    }
}

impl PartialOrd for Decimal {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

impl fmt::Display for Decimal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        if self.neg {
            f.write_str("-")?;
        }
        let digits = self.coeff.to_string();
        let exp = self.msb_exp10();
        if !(-6..21).contains(&exp) {
            f.write_str(&digits[..1])?;
            if digits.len() > 1 {
                write!(f, ".{}", &digits[1..])?;
            }
            return write!(f, "e{exp}");
        }
        let point = exp + 1;
        if point <= 0 {
            f.write_str("0.")?;
            for _ in point..0 {
                f.write_str("0")?;
            }
            return f.write_str(&digits);
        }
        let point = point as usize;
        if point < digits.len() {
            write!(f, "{}.{}", &digits[..point], &digits[point..])
        } else {
            f.write_str(&digits)?;
            for _ in digits.len()..point {
                f.write_str("0")?;
            }
            Ok(())
        }
    }
}

impl fmt::Debug for Decimal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        fmt::Display::fmt(self, f)
    }
}

impl Serialize for Decimal {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(self)
    }
}

impl<'de> Deserialize<'de> for Decimal {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let raw = Box::<RawValue>::deserialize(deserializer)?;
        // 裸数字来自旧版持久化快照，其中可能有略低于新上游价格输入范围
        // 的 f64 次正规值；字符串也承载新的计算输出。新同步另做输入校验。
        Self::parse_json(raw.get(), OUTPUT).map_err(serde::de::Error::custom)
    }
}

/// 日汇总可行性判定用的有理数，分母正且分子分母互素。
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct BigRat {
    neg: bool,
    num: BigUint,
    den: BigUint,
}

impl BigRat {
    pub(crate) const ZERO: Self = Self {
        neg: false,
        num: BigUint::ZERO,
        den: BigUint::ONE,
    };
    pub(crate) const ONE: Self = Self {
        neg: false,
        num: BigUint::ONE,
        den: BigUint::ONE,
    };

    pub(crate) fn from_decimal(value: &Decimal) -> Self {
        if value.exp10 >= 0 {
            return Self {
                neg: value.neg,
                num: value.coeff.mul_pow10(value.exp10 as usize),
                den: BigUint::ONE,
            };
        }
        Self::normalized(
            value.neg,
            value.coeff.clone(),
            BigUint::ONE.mul_pow10(value.exp10.unsigned_abs() as usize),
        )
    }

    /// 把共享最小指数作为单位，将十进制系数转成整数。调用方先限制跨度。
    pub(crate) fn from_scaled_integer(value: &Decimal, common_exp: i32) -> Option<Self> {
        if value.is_zero() {
            return Some(Self::ZERO);
        }
        let shift = value.exp10.checked_sub(common_exp)?;
        if !(0..=INTERMEDIATE.msb - INTERMEDIATE.lsb).contains(&shift) {
            return None;
        }
        Some(Self {
            neg: value.neg,
            num: value.coeff.mul_pow10(shift as usize),
            den: BigUint::ONE,
        })
    }

    fn normalized(neg: bool, num: BigUint, den: BigUint) -> Self {
        debug_assert!(!den.is_zero());
        if num.is_zero() {
            return Self::ZERO;
        }
        let (num, den) = cancel_pair(&num, &den);
        Self { neg, num, den }
    }

    pub(crate) fn is_zero(&self) -> bool {
        self.num.is_zero()
    }

    pub(crate) fn is_negative(&self) -> bool {
        self.neg
    }

    pub(crate) fn add(&self, other: &Self) -> Self {
        self.add_signed(other, other.neg)
    }

    pub(crate) fn sub(&self, other: &Self) -> Self {
        self.add_signed(other, !other.neg)
    }

    fn add_signed(&self, other: &Self, other_neg: bool) -> Self {
        if other.is_zero() {
            return self.clone();
        }
        if self.is_zero() {
            return Self {
                neg: other_neg,
                ..other.clone()
            };
        }
        let (left_factor, right_factor) = cancel_pair(&self.den, &other.den);
        let (neg, num) = signed_add(
            self.neg,
            self.num.mul_big(&right_factor),
            other_neg,
            other.num.mul_big(&left_factor),
        );
        Self::normalized(neg, num, self.den.mul_big(&right_factor))
    }

    pub(crate) fn mul(&self, other: &Self) -> Self {
        if self.is_zero() || other.is_zero() {
            return Self::ZERO;
        }
        let (a, d) = cancel_pair(&self.num, &other.den);
        let (b, c) = cancel_pair(&other.num, &self.den);
        Self {
            neg: self.neg ^ other.neg,
            num: a.mul_big(&b),
            den: c.mul_big(&d),
        }
    }

    pub(crate) fn div(&self, other: &Self) -> Option<Self> {
        if other.is_zero() {
            return None;
        }
        if self.is_zero() {
            return Some(Self::ZERO);
        }
        let (a, b) = cancel_pair(&self.num, &other.num);
        let (c, d) = cancel_pair(&self.den, &other.den);
        Some(Self {
            neg: self.neg ^ other.neg,
            num: a.mul_big(&d),
            den: b.mul_big(&c),
        })
    }

    fn magnitude_cmp(&self, other: &Self) -> Ordering {
        if self.den == other.den || self.is_zero() || other.is_zero() {
            self.num.cmp(&other.num)
        } else {
            self.num
                .mul_big(&other.den)
                .cmp(&other.num.mul_big(&self.den))
        }
    }
}

fn cancel_pair(a: &BigUint, b: &BigUint) -> (BigUint, BigUint) {
    if *a == BigUint::ONE || *b == BigUint::ONE {
        return (a.clone(), b.clone());
    }
    let gcd = a.gcd(b);
    if gcd == BigUint::ONE {
        return (a.clone(), b.clone());
    }
    let (a, rem_a) = a.div_rem_big(&gcd).expect("最大公约数非零");
    let (b, rem_b) = b.div_rem_big(&gcd).expect("最大公约数非零");
    debug_assert!(rem_a.is_zero() && rem_b.is_zero());
    (a, b)
}

impl Ord for BigRat {
    fn cmp(&self, other: &Self) -> Ordering {
        match (self.neg, other.neg) {
            (false, false) => self.magnitude_cmp(other),
            (true, true) => other.magnitude_cmp(self),
            _ => other.neg.cmp(&self.neg),
        }
    }
}

impl PartialOrd for BigRat {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}

#[cfg(test)]
mod tests {
    use super::{BigRat, Decimal};
    use crate::bigint::BigUint;

    fn dec(s: &str) -> Decimal {
        Decimal::parse_input(s).unwrap()
    }

    #[test]
    fn keeps_raw_json_and_toml_amounts_exact() {
        let naked = "0.1234567890123456789";
        let quoted = r#""0.1234567890123456789""#;
        let expected = dec(naked);
        assert_eq!(Decimal::from_raw_json(quoted).unwrap(), expected);
        assert_eq!(Decimal::from_raw_json(naked).unwrap(), expected);
        assert_eq!(serde_json::from_str::<Decimal>(naked).unwrap(), expected);
        assert_eq!(serde_json::from_str::<Decimal>(quoted).unwrap(), expected);
        assert_eq!(serde_json::to_string(&expected).unwrap(), quoted);
        assert_eq!(
            serde_json::from_value::<Decimal>(serde_json::json!(naked)).unwrap(),
            expected
        );
        let neighbor = serde_json::from_str::<Decimal>("0.1234567890123456790").unwrap();
        assert!(neighbor > expected);
        assert_eq!(
            Decimal::parse_raw_toml_number("+1_000.500_00e-2").unwrap(),
            dec("10.005")
        );
        assert_eq!(
            dec("0.00000014").checked_mul_pow10(6).unwrap().to_string(),
            "0.14"
        );
        assert_eq!(
            dec("12144.004567890123456789")
                .to_legacy_f64_string()
                .as_deref(),
            Some("12144.004567890124")
        );
    }

    #[test]
    fn canonical_zero_order_and_invalid_inputs() {
        for input in ["0", "0.00", "-0", "+0e-5"] {
            assert_eq!(dec(input), Decimal::ZERO);
        }
        assert_eq!(dec("12144.500").to_string(), "12144.5");
        assert_eq!(dec("1.2300e-20").to_string(), "1.23e-20");
        assert!(dec("0.00099") < dec("0.001"));
        assert!(dec("-0.001") < dec("-0.00099"));
        assert!(dec("-10.4") < dec("-10.3999999999999999999"));
        assert!(dec("0.00000000000000000105") < dec("0.0000000000000000011"));
        for bad in ["", "inf", "-Inf", "NaN", " 1 ", ".", "1e", "1e-+2", "1e2.3"] {
            assert!(Decimal::parse_input(bad).is_err(), "{bad}");
        }
        for bad in ["+1", "01", ".5", "2.", r#""1""#, "true", "null", "{}"] {
            assert!(Decimal::parse_raw_json_number(bad).is_err(), "{bad}");
        }
        assert!(Decimal::parse_raw_toml_number("3__0").is_err());
        assert!(Decimal::parse_raw_toml_number("1e_2").is_err());
    }

    #[test]
    fn input_intermediate_and_output_bounds_are_independent_of_order() {
        assert!(Decimal::parse_input("1e308").is_ok());
        assert!(Decimal::parse_input("1e309").is_err());
        assert!(Decimal::parse_input("1e-309").is_err());
        assert!(Decimal::from_raw_json("5e-324").is_err());
        assert_eq!(
            serde_json::from_str::<Decimal>("5e-324")
                .unwrap()
                .to_string(),
            "5e-324",
            "旧快照的最小 f64 值按原始裸数字读取"
        );
        assert!(Decimal::parse_input(&"1".repeat(128)).is_ok());
        assert!(Decimal::parse_input(&"1".repeat(129)).is_err());
        for (large, small, expected) in [
            ("5e999", "1e999", Some("1.1e1000")),
            ("5e1000", "1e1000", None),
        ] {
            let a = Decimal::parse_stored(large).unwrap();
            let b = Decimal::parse_stored(small).unwrap();
            for [first, middle, last] in [[&a, &a, &b], [&a, &b, &a], [&b, &a, &a]] {
                let left = first
                    .checked_add(middle)
                    .unwrap()
                    .checked_add(last)
                    .unwrap();
                let right = first
                    .checked_add(&middle.checked_add(last).unwrap())
                    .unwrap();
                assert_eq!(left, right);
                assert_eq!(
                    left.validate_output_bounds()
                        .ok()
                        .map(|()| left.to_string())
                        .as_deref(),
                    expected
                );
            }
        }
        let reparsed = serde_json::from_str::<Decimal>(r#""1.1e1000""#).unwrap();
        assert_eq!(serde_json::to_string(&reparsed).unwrap(), r#""1.1e1000""#);
        let highest = dec("1e308").checked_mul_pow10(716).unwrap();
        let lowest = dec("1e-308").checked_mul_pow10(-716).unwrap();
        let difference = highest
            .checked_add(&lowest)
            .unwrap()
            .checked_sub(&highest)
            .unwrap();
        assert_eq!(difference, lowest);
        assert!(highest.checked_mul_pow10(1).is_none());
        assert!(lowest.checked_mul_pow10(-1).is_none());
    }

    #[test]
    fn exact_checked_decimal_arithmetic() {
        assert_eq!(dec("0.1").checked_add(&dec("0.2")).unwrap(), dec("0.3"));
        assert_eq!(
            dec("33088.994").checked_add(&dec("12144.004")).unwrap(),
            dec("45232.998")
        );
        assert_eq!(dec("5.15").checked_sub(&dec("5.16")).unwrap(), dec("-0.01"));
        assert_eq!(
            dec("-0.25").checked_mul(&dec("0.004")).unwrap(),
            dec("-0.001")
        );
        assert_eq!(
            dec("1e308")
                .checked_mul_scaled(&Decimal::from(1_000_000_u64), -6)
                .unwrap(),
            dec("1e308")
        );
        assert_eq!(dec("0.0144").heap_bytes(), 0);
        assert!(dec("0.1234567890123456789012345").heap_bytes() > 0);
    }

    #[test]
    fn big_rat_keeps_one_third_exact() {
        let three = BigRat::from_decimal(&dec("3"));
        let one_third = BigRat::ONE.div(&three).unwrap();
        let two_thirds = one_third.add(&one_third);
        assert!(one_third < two_thirds);
        assert_eq!(two_thirds.add(&one_third), BigRat::ONE);
        assert_eq!(one_third.mul(&three), BigRat::ONE);
        assert_eq!(BigRat::ONE.sub(&two_thirds), one_third);
        assert!(one_third.sub(&two_thirds).is_negative());
        assert!(one_third.sub(&one_third).is_zero());
        assert!(one_third.div(&BigRat::ZERO).is_none());
        assert_eq!(
            BigRat::from_scaled_integer(&dec("0.1234567890123456789"), -19).unwrap(),
            BigRat::from_decimal(&dec("1234567890123456789"))
        );
    }

    #[test]
    fn limb_arithmetic_normalizes_and_preserves_quotient_remainder() {
        let num = |s: &str| s.parse::<BigUint>().unwrap();
        let limb_boundary = num("1000000000000000000000000000000000000");
        assert_eq!(
            limb_boundary.checked_sub(&BigUint::from(1_u64)).unwrap(),
            num("999999999999999999999999999999999999")
        );
        assert!(BigUint::ZERO.checked_sub(&limb_boundary).is_none());
        let small = BigUint::from(u64::MAX);
        assert_eq!(
            small.mul_u64(u64::MAX).to_u128(),
            Some(u128::from(u64::MAX).pow(2))
        );
        assert_eq!(
            small.mul_pow10(18),
            small.mul_u64(1_000_000_000_000_000_000)
        );
        assert_eq!(small.decimal_digits(), 20);
        let mut shifted = num("12345678901234567890").mul_pow10(36);
        assert_eq!(shifted.strip_trailing_decimal_zeros(), 37);
        assert_eq!(shifted, num("1234567890123456789"));
        let huge = num("1624702778328798274359823741987265982819237429884318843");
        let divisors = [
            num("18446744073709551615"),
            num("18446744073709551616"),
            num("2000000000000000001000000000000000000"),
            num("9876543210987654321098765432109876543219876543"),
        ];
        for d in &divisors {
            let n = huge.mul_big(d).checked_sub(&BigUint::from(7_u64)).unwrap();
            let (q, r) = n.div_rem_big(d).unwrap();
            assert_eq!(q, huge.checked_sub(&BigUint::from(1_u64)).unwrap());
            assert_eq!(r, d.checked_sub(&BigUint::from(7_u64)).unwrap());
            assert_eq!(q.mul_big(d) + &r, n);
        }
        let factor = num("2000000000000000000000000000000000000000000000000996");
        let a = factor.mul_u64(19);
        let b = factor.mul_u64(53);
        assert_eq!(a.gcd(&b), factor);
    }

    #[test]
    fn multi_limb_division_matches_native_128bit_quotients() {
        let mut state = 4_885_796_741_u64;
        let mut next = || {
            state = state
                .wrapping_mul(2862933555777941757)
                .wrapping_add(3037000493);
            u128::from(state)
        };
        for i in 0..1024 {
            let lhs = (next() << 64) | next();
            let rhs = match i % 4 {
                0 => (next() << 64) | next(),
                1 => ((next() % 999_999_999_999_999_999) << 64) | next(),
                2 => u128::from(u64::MAX) + 1 + next(),
                _ => next(),
            }
            .max(1);
            let (quotient, remainder) =
                BigUint::from(lhs).div_rem_big(&BigUint::from(rhs)).unwrap();
            assert_eq!(quotient.to_u128(), Some(lhs / rhs));
            assert_eq!(remainder.to_u128(), Some(lhs % rhs));
        }
    }
}
